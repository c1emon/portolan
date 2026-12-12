package rfc2136

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"

	p "github.com/c1emon/portolan/internal/publisher"
	"github.com/miekg/dns"
)

var _ p.MarkerAdapter = (*Adapter)(nil)

func (a *Adapter) Adopt(ctx context.Context, c p.Change) p.Result { return a.apply(ctx, c, true) }
func (a *Adapter) Write(ctx context.Context, c p.Change) p.Result { return a.apply(ctx, c, false) }

func (a *Adapter) apply(ctx context.Context, c p.Change, adopt bool) p.Result {
	send, result := a.Prepare(ctx, c, adopt)
	if send == nil {
		return result
	}
	return send()
}
func (a *Adapter) Prepare(ctx context.Context, c p.Change, adopt bool) (func() p.Result, p.Result) {
	current, err := a.Read(ctx, c.Host)
	if err != nil {
		return nil, p.Result{Status: p.Rejected, Recovery: p.Retry, Reason: err.Error()}
	}
	if current.Conflict != "" {
		return nil, p.Result{Status: p.Conflict, Reason: current.Conflict}
	}
	if c.Before.Conflict != "" || c.Before.Pending || !slices.Equal(current.Members, c.Before.Members) {
		return nil, p.Result{Status: p.Conflict, Reason: "stale DNS observation"}
	}
	host := dns.Fqdn(normalize(c.Host))
	after, err := expected(host, a.zone, current.Members, c, adopt)
	if err != nil {
		return nil, p.Result{Status: p.Conflict, Reason: err.Error()}
	}
	update := a.update(host, current.Members, after)
	if len(update.Ns) == 0 {
		return nil, p.Result{Status: p.Rejected, Reason: "empty DNS update"}
	}
	return func() p.Result {
		response, err := a.exchange(ctx, update)
		if err != nil {
			return p.Result{Status: p.Unknown, Reason: err.Error()}
		}
		reason := fmt.Sprintf("DNS UPDATE rcode %d (%s)", response.Rcode, dns.RcodeToString[response.Rcode])
		switch response.Rcode {
		case dns.RcodeSuccess:
		case dns.RcodeNameError, dns.RcodeNXRrset, dns.RcodeYXDomain, dns.RcodeYXRrset:
			return p.Result{Status: p.Conflict, Recovery: p.Review, Code: response.Rcode, Reason: reason}
		case dns.RcodeRefused, dns.RcodeNotAuth:
			return p.Result{Status: p.Rejected, Recovery: p.Permission, Reason: reason}
		case dns.RcodeNotZone, dns.RcodeFormatError, dns.RcodeNotImplemented:
			return p.Result{Status: p.Rejected, Recovery: p.Review, Code: response.Rcode, Reason: reason}
		default:
			return p.Result{Status: p.Unknown, Reason: reason}
		}
		read, err := a.Read(ctx, host)
		if err != nil {
			return p.Result{Status: p.Written, Reason: err.Error()}
		}
		if read.Conflict != "" {
			return p.Result{Status: p.Written, Reason: read.Conflict}
		}
		if !slices.Equal(read.Members, after) {
			return p.Result{Status: p.Written, Reason: "authoritative readback differs from expected DNS members"}
		}
		return p.Result{Status: p.Verified, ID: c.Proof}
	}, p.Result{}
}

func expected(host, zone string, before []p.Member, c p.Change, adopt bool) ([]p.Member, error) {
	if !token.MatchString(c.Proof) || c.Want != nil && !validValue(host, zone, *c.Want) {
		return nil, errors.New("invalid proof or desired DNS member")
	}
	after := slices.Clone(before)
	index := -1
	for i, m := range before {
		if m.ID == c.ID {
			index = i
			continue
		}
		if m.Proof == c.Proof || c.Want != nil && (m.Type == c.Want.Type && m.Data == c.Want.Data || m.Type == "CNAME" || c.Want.Type == "CNAME") {
			return nil, errors.New("DNS member or proof collision")
		}
	}
	if adopt {
		if index < 0 || c.Want == nil || before[index].Proof != "" || before[index].Value != *c.Want {
			return nil, errors.New("adoption selection changed")
		}
		after[index].ID, after[index].Proof = c.Proof, c.Proof
		return after, nil
	}
	if c.ID != "" && (index < 0 || before[index].Proof != c.Proof) {
		return nil, errors.New("missing owned DNS member")
	}
	if c.Want == nil {
		if index < 0 {
			return nil, errors.New("delete without owned DNS member")
		}
		return slices.Delete(after, index, index+1), nil
	}
	want := *c.Want
	if index >= 0 && before[index].Type != want.Type {
		return nil, errors.New("record type change needs separate steps")
	}
	for i, m := range before {
		if m.Type != want.Type || m.TTL == want.TTL || i == index {
			continue
		}
		// Only a TTL-only operation may touch another member.
		approved := c.Approved[m.Proof]
		next := m.Value
		next.TTL = want.TTL
		if index < 0 || before[index].Data != want.Data || m.Proof == "" || approved == nil || *approved != next {
			return nil, errors.New("shared RRset TTL change requires all members owned and approved")
		}
		after[i].Value = next
	}
	member := p.Member{ID: c.Proof, Proof: c.Proof, Value: want}
	if index < 0 {
		after = append(after, member)
	} else {
		after[index] = member
	}
	sortMembers(after)
	return after, nil
}

func businessRR(host string, v p.Value) dns.RR {
	h := dns.RR_Header{Name: host, Rrtype: dns.StringToType[v.Type], Class: dns.ClassINET, Ttl: uint32(v.TTL)}
	switch v.Type {
	case "A":
		return &dns.A{Hdr: h, A: net.ParseIP(v.Data).To4()}
	case "AAAA":
		return &dns.AAAA{Hdr: h, AAAA: net.ParseIP(v.Data)}
	default:
		return &dns.CNAME{Hdr: h, Target: dns.Fqdn(v.Data)}
	}
}
func markerRR(name string, m p.Member) dns.RR {
	return &dns.TXT{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 60}, Txt: markerText(m)}
}

func (a *Adapter) update(host string, before, after []p.Member) *dns.Msg {
	u := new(dns.Msg).SetUpdate(a.zone)
	u.Used([]dns.RR{&dns.TXT{Hdr: dns.RR_Header{Name: "_portolan-id." + a.zone, Rrtype: dns.TypeTXT}, Txt: []string{a.identity}}})
	for _, name := range ancestors(host, a.zone) {
		u.RRsetNotUsed([]dns.RR{&dns.NS{Hdr: dns.RR_Header{Name: name, Rrtype: dns.TypeNS}}})
	}
	mark := marker(host, a.zone)
	var markers []dns.RR
	sets := map[string][]dns.RR{}
	for _, m := range before {
		sets[m.Type] = append(sets[m.Type], businessRR(host, m.Value))
		if m.Proof != "" {
			markers = append(markers, markerRR(mark, m))
		}
	}
	if len(markers) == 0 {
		u.NameNotUsed([]dns.RR{&dns.ANY{Hdr: dns.RR_Header{Name: mark}}})
	} else {
		u.Used(markers)
	}
	if len(before) == 0 && len(after) == 1 && after[0].Type == "CNAME" {
		u.NameNotUsed([]dns.RR{&dns.ANY{Hdr: dns.RR_Header{Name: host}}})
	} else {
		for _, typ := range a.Types() {
			if len(sets[typ]) > 0 {
				u.Used(sets[typ])
			} else {
				u.RRsetNotUsed([]dns.RR{&dns.ANY{Hdr: dns.RR_Header{Name: host, Rrtype: dns.StringToType[typ]}}})
			}
		}
	}
	// RFC 2136 helpers mutate RR headers. Construct fresh records for each
	// section, and delete exact values before inserting replacements.
	u.Remove(difference(host, mark, before, after))
	u.Insert(difference(host, mark, after, before))
	return u
}

func difference(host, mark string, from, to []p.Member) []dns.RR {
	var out []dns.RR
	for _, m := range from {
		if !slices.ContainsFunc(to, func(n p.Member) bool { return m.Value == n.Value }) {
			out = append(out, businessRR(host, m.Value))
		}
		if m.Proof != "" && !slices.ContainsFunc(to, func(n p.Member) bool { return m.Proof == n.Proof && m.Type == n.Type && m.Data == n.Data }) {
			out = append(out, markerRR(mark, m))
		}
	}
	return out
}
