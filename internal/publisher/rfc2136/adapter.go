// Package rfc2136 publishes owned RRset members to one authoritative IN zone.
package rfc2136

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/c1emon/portolan/internal/publication"
	"github.com/c1emon/portolan/internal/publisher"
	"github.com/miekg/dns"
)

type Adapter struct {
	server, zone, key, identity string
	client                      dns.Client
}

var token = regexp.MustCompile("^[a-zA-Z0-9_.-]{1,255}$")

func New(server, zone, keyName, identity, secret string) (*Adapter, error) {
	host, port, err := net.SplitHostPort(server)
	n, parseErr := strconv.ParseUint(port, 10, 16)
	_, ipErr := netip.ParseAddr(host)
	if err != nil || parseErr != nil || n == 0 || (ipErr != nil && !publication.Host(normalize(host))) {
		return nil, errors.New("invalid RFC 2136 server host:port")
	}
	zone, keyName = normalize(zone), normalize(keyName)
	if !publication.Host(zone) || len("_portolan-id."+zone) > 253 {
		return nil, errors.New("invalid RFC 2136 zone")
	}
	if !publication.Host(keyName) || !token.MatchString(identity) {
		return nil, errors.New("invalid RFC 2136 key name or identity")
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(secret)
	if err != nil || len(raw) == 0 || strings.ContainsAny(secret, "\r\n") {
		return nil, errors.New("invalid Base64 TSIG credential")
	}
	key := dns.Fqdn(keyName)
	return &Adapter{server: server, zone: dns.Fqdn(zone), key: key, identity: identity,
		client: dns.Client{Net: "tcp", Timeout: 4 * time.Second, TsigSecret: map[string]string{key: secret}}}, nil
}

func normalize(s string) string    { return strings.ToLower(strings.TrimSuffix(s, ".")) }
func (a *Adapter) Types() []string { return []string{"A", "AAAA", "CNAME"} }

func marker(host, zone string) string {
	if host == zone {
		return "_portolan." + zone
	}
	return strings.TrimSuffix(host, zone) + "_portolan." + zone
}

func ValidateHost(host, zone string) error {
	host, zone = normalize(host), normalize(zone)
	if !publication.Host(host) || !publication.Host(zone) || !dns.IsSubDomain(zone, host) {
		return errors.New("invalid, reserved or out-of-zone RFC 2136 owner")
	}
	if len(marker(dns.Fqdn(host), dns.Fqdn(zone))) > 254 {
		return errors.New("RFC 2136 marker name too long")
	}
	return nil
}

func (a *Adapter) exchange(ctx context.Context, q *dns.Msg) (*dns.Msg, error) {
	q.SetTsig(a.key, dns.HmacSHA256, 300, time.Now().Unix())
	r, _, err := a.client.ExchangeContext(ctx, q, a.server)
	if err != nil {
		return nil, fmt.Errorf("signed TCP exchange: %w", err)
	}
	// ExchangeContext verifies a MAC only when a TSIG is present.
	sig := r.IsTsig()
	if sig == nil || sig.Hdr.Name != a.key || sig.Hdr.Class != dns.ClassANY || sig.Hdr.Ttl != 0 ||
		!strings.EqualFold(sig.Algorithm, dns.HmacSHA256) || sig.Error != 0 || sig.OrigId != q.Id || sig.Fudge > 300 {
		return nil, errors.New("missing or invalid response TSIG")
	}
	for _, rr := range r.Extra[:len(r.Extra)-1] {
		if rr.Header().Rrtype == dns.TypeTSIG {
			return nil, errors.New("duplicate response TSIG")
		}
	}
	// RFC 2136 §3.8 allows an UPDATE reply to omit all original sections.
	// The response MAC still binds it to the signed request.
	omitted := q.Opcode == dns.OpcodeUpdate && len(r.Question) == 0 && len(r.Answer) == 0 && len(r.Ns) == 0
	echoed := len(r.Question) == 1 && r.Question[0] == q.Question[0]
	if !r.Response || r.Truncated || r.Opcode != q.Opcode || (!omitted && !echoed) {
		return nil, errors.New("mismatched DNS response")
	}
	return r, nil
}

// query accepts a negative answer only with proof from this zone. A CNAME
// at the requested owner takes precedence over the result of following it.
func (a *Adapter) query(ctx context.Context, name string, typ uint16) ([]dns.RR, bool, error) {
	q := new(dns.Msg).SetQuestion(name, typ)
	q.RecursionDesired = false
	r, err := a.exchange(ctx, q)
	if err != nil {
		return nil, false, fmt.Errorf("%s %s: %w", name, dns.TypeToString[typ], err)
	}
	if !r.Authoritative || (r.Rcode != dns.RcodeSuccess && r.Rcode != dns.RcodeNameError) {
		return nil, false, fmt.Errorf("untrusted %s %s response (AA=%t rcode=%d)", name, dns.TypeToString[typ], r.Authoritative, r.Rcode)
	}
	var out []dns.RR
	following := false
	for _, rr := range r.Answer {
		h := rr.Header()
		if h.Rrtype == dns.TypeDNAME && dns.IsSubDomain(h.Name, name) {
			return nil, false, fmt.Errorf("possible DNAME synthesis for %s", name)
		}
		if !strings.EqualFold(h.Name, name) {
			continue
		}
		if h.Class != dns.ClassINET || h.Rrtype != typ && h.Rrtype != dns.TypeCNAME {
			return nil, false, fmt.Errorf("unexpected answer for %s", name)
		}
		if h.Rrtype == typ && r.Rcode != dns.RcodeSuccess {
			return nil, false, errors.New("contradictory NXDOMAIN")
		}
		if len(out) > 0 && h.Rrtype != out[0].Header().Rrtype {
			return nil, false, fmt.Errorf("mixed alias and business answers for %s", name)
		}
		following = h.Rrtype != typ
		out = append(out, rr)
	}
	// A, AAAA or NS lookups may follow an alias across zones. Authority
	// metadata and NXDOMAIN then refer to its target, not the owner.
	if following {
		return out, false, nil
	}
	soa := false
	for _, rr := range r.Ns {
		h := rr.Header()
		if h.Rrtype != dns.TypeNS && h.Rrtype != dns.TypeSOA {
			continue
		}
		if h.Class != dns.ClassINET || !strings.EqualFold(h.Name, a.zone) || h.Rrtype == dns.TypeSOA && soa {
			return nil, false, fmt.Errorf("referral or foreign SOA for %s", name)
		}
		soa = soa || h.Rrtype == dns.TypeSOA
	}
	if len(out) > 0 {
		return out, false, nil
	}
	if !soa || len(r.Answer) > 0 {
		return nil, false, fmt.Errorf("unproven negative answer for %s", name)
	}
	return nil, r.Rcode == dns.RcodeNameError, nil
}

func (a *Adapter) Scope(ctx context.Context) (string, error) {
	records, _, err := a.query(ctx, a.zone, dns.TypeSOA)
	if err != nil {
		return "", err
	}
	if len(records) != 1 || records[0].Header().Rrtype != dns.TypeSOA {
		return "", errors.New("expected one authoritative apex SOA")
	}
	// An absent identity owner could otherwise inherit a wildcard TXT.
	if err := a.checkWildcard(ctx, a.zone); err != nil {
		return "", err
	}
	records, _, err = a.query(ctx, "_portolan-id."+a.zone, dns.TypeTXT)
	if err != nil {
		return "", err
	}
	if len(records) != 1 {
		return "", errors.New("expected unique zone identity")
	}
	id, ok := records[0].(*dns.TXT)
	if !ok || len(id.Txt) != 1 || id.Txt[0] != a.identity {
		return "", errors.New("zone identity mismatch")
	}
	return "rfc2136/" + normalize(a.zone) + "/" + a.identity, nil
}

func (a *Adapter) Connection() [32]byte {
	return publisher.Connection(a.server, a.zone, a.key, a.identity, a.client.TsigSecret[a.key])
}
