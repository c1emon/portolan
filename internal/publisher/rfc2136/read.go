package rfc2136

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/c1emon/portolan/internal/publication"
	p "github.com/c1emon/portolan/internal/publisher"
	"github.com/miekg/dns"
)

func ancestors(host, zone string) []string {
	var names []string
	for _, name := range []string{host, marker(host, zone)} {
		for name != zone {
			if !slices.Contains(names, name) {
				names = append(names, name)
			}
			_, name, _ = strings.Cut(name, ".")
		}
	}
	return names
}

func (a *Adapter) checkWildcard(ctx context.Context, parent string) error {
	_, absent, err := a.query(ctx, "*."+parent, dns.TypeNS)
	if err != nil {
		return err
	}
	if !absent {
		return fmt.Errorf("cannot exclude wildcard synthesis under %s", parent)
	}
	return nil
}

func (a *Adapter) checkPath(ctx context.Context, host string) ([]dns.RR, bool, error) {
	var aliases []dns.RR
	// The apex already exists by virtue of its verified SOA. For any
	// other owner the NS query distinguishes NXDOMAIN from NODATA.
	ownerAbsent := false
	checked := map[string]bool{a.zone: true} // Scope already checked the apex wildcard.
	for _, name := range ancestors(host, a.zone) {
		rr, absent, err := a.query(ctx, name, dns.TypeNS)
		if err != nil {
			return nil, false, err
		}
		if name == host {
			ownerAbsent = absent
		}
		for _, record := range rr {
			if name != host || record.Header().Rrtype != dns.TypeCNAME {
				return nil, false, fmt.Errorf("delegation or alias at %s", name)
			}
			aliases = append(aliases, record)
		}
		_, parent, _ := strings.Cut(name, ".")
		if checked[parent] {
			continue
		}
		checked[parent] = true
		if err := a.checkWildcard(ctx, parent); err != nil {
			return nil, false, err
		}
	}
	return aliases, ownerAbsent, nil
}

func validValue(host, zone string, v p.Value) bool {
	if v.Proxied || v.TTL < 1 || v.TTL > 2147483647 {
		return false
	}
	if v.Type == "CNAME" {
		return host != zone && publication.Host(v.Data) && dns.Fqdn(v.Data) != host
	}
	ip, err := netip.ParseAddr(v.Data)
	return err == nil && ip.Zone() == "" && ip.String() == v.Data && !ip.Is4In6() && (v.Type == "A" && ip.Is4() || v.Type == "AAAA" && ip.Is6())
}

func valueOf(rr dns.RR) (p.Value, error) {
	h := rr.Header()
	v := p.Value{Type: dns.TypeToString[h.Rrtype], TTL: int(h.Ttl)}
	switch r := rr.(type) {
	case *dns.A:
		v.Data = r.A.String()
	case *dns.AAAA:
		v.Data = r.AAAA.String()
	case *dns.CNAME:
		v.Data = normalize(r.Target)
	default:
		return p.Value{}, errors.New("unexpected DNS type")
	}
	return v, nil
}

func sortMembers(m []p.Member) {
	slices.SortFunc(m, func(x, y p.Member) int {
		if x.Type != y.Type {
			return strings.Compare(x.Type, y.Type)
		}
		return strings.Compare(x.Data, y.Data)
	})
}

func (a *Adapter) Read(ctx context.Context, host string) (p.View, error) {
	if err := ValidateHost(host, a.zone); err != nil {
		return p.View{}, err
	}
	host = dns.Fqdn(normalize(host))
	if _, err := a.Scope(ctx); err != nil {
		return p.View{}, err
	}
	aliases, ownerAbsent, err := a.checkPath(ctx, host)
	if err != nil {
		return p.View{}, err
	}
	records := aliases
	for _, typ := range []uint16{dns.TypeA, dns.TypeAAAA, dns.TypeCNAME} {
		rr, absent, err := a.query(ctx, host, typ)
		if err != nil {
			return p.View{}, err
		}
		if absent != ownerAbsent {
			return p.View{}, fmt.Errorf("inconsistent DNS owner existence for %s", host)
		}
		// An alias at the owner is returned for every type, including NS.
		// Never let an earlier answer mask a later absence. decode checks
		// that all observed alias targets and TTLs agree.
		hasAlias := len(rr) > 0 && rr[0].Header().Rrtype == dns.TypeCNAME
		if hasAlias != (len(aliases) > 0) {
			return p.View{}, fmt.Errorf("inconsistent CNAME observations for %s", host)
		}
		records = append(records, rr...)
	}
	marks, _, err := a.query(ctx, marker(host, a.zone), dns.TypeTXT)
	if err != nil {
		return p.View{}, err
	}
	return decode(host, a.zone, records, marks), nil
}

func decode(host, zone string, records, marks []dns.RR) p.View {
	byData := map[string]p.Member{}
	ttls := map[string]int{}
	for _, rr := range records {
		v, err := valueOf(rr)
		if err != nil || !validValue(host, zone, v) || ttls[v.Type] != 0 && ttls[v.Type] != v.TTL {
			return p.View{Conflict: "invalid DNS member or inconsistent RRset TTL"}
		}
		ttls[v.Type] = v.TTL
		k := v.Type + ":" + v.Data
		byData[k] = p.Member{Value: v, ID: "manual:" + k}
	}
	if ttls["CNAME"] != 0 && len(byData) != 1 {
		return p.View{Conflict: "conflicting CNAME"}
	}
	seen := map[string]bool{}
	for _, rr := range marks {
		txt, ok := rr.(*dns.TXT)
		if !ok {
			return p.View{Conflict: "unexpected marker type"}
		}
		fields := strings.Split(strings.Join(txt.Txt, ""), " ")
		if len(fields) != 4 || fields[0] != "v1" || !token.MatchString(fields[3]) {
			return p.View{Conflict: "invalid ownership marker"}
		}
		k := fields[1] + ":" + fields[2]
		m, ok := byData[k]
		if !ok || m.Proof != "" || seen[fields[3]] {
			return p.View{Conflict: "orphaned or duplicate ownership marker"}
		}
		m.ID, m.Proof = fields[3], fields[3]
		if txt.Hdr.Ttl != 60 || !slices.Equal(txt.Txt, markerText(m)) {
			return p.View{Conflict: "noncanonical ownership marker"}
		}
		seen[m.Proof] = true
		byData[k] = m
	}
	var v p.View
	for _, m := range byData {
		v.Members = append(v.Members, m)
	}
	sortMembers(v.Members)
	return v
}

func markerText(m p.Member) []string {
	s := "v1 " + m.Type + " " + m.Data + " " + m.Proof
	var chunks []string
	for len(s) > 255 {
		chunks = append(chunks, s[:255])
		s = s[255:]
	}
	return append(chunks, s)
}
