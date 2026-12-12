package rfc2136

import (
	"slices"
	"strings"
	"testing"

	p "github.com/c1emon/portolan/internal/publisher"
	"github.com/miekg/dns"
)

const host = "blog.eu." + zone
const mark = "blog.eu._portolan." + zone

var first = p.Member{ID: "first", Proof: "first", Value: p.Value{Type: "A", Data: "192.0.2.1", TTL: 60}}
var second = p.Member{ID: "second", Proof: "second", Value: p.Value{Type: "A", Data: "192.0.2.2", TTL: 60}}

func TestReadSignedMembers(t *testing.T) {
	for _, owner := range []string{host, zone} {
		t.Run(owner, func(t *testing.T) {
			markerName := mark
			if owner == zone {
				markerName = "_portolan." + zone
			}
			ipv6 := p.Member{ID: "manual:AAAA:2001:db8::1", Value: p.Value{Type: "AAAA", Data: "2001:db8::1", TTL: 120}}
			records := []dns.RR{businessRR(owner, second.Value), businessRR(owner, first.Value), businessRR(owner, first.Value), businessRR(owner, ipv6.Value), markerRR(markerName, first), markerRR(markerName, second)}
			a := testServer(t, func(q, r *dns.Msg) { authority(t, q, r, records) })
			v, err := a.Read(t.Context(), normalize(owner))
			if err != nil || !slices.Equal(v.Members, []p.Member{first, second, ipv6}) {
				t.Fatalf("read %+v: %v", v, err)
			}
		})
	}
}

func TestLongAliasIgnoresTarget(t *testing.T) {
	alias := p.Member{ID: "aliasProof", Proof: "aliasProof", Value: p.Value{Type: "CNAME", Data: strings.Repeat("abcd.", 48) + "example.org", TTL: 2147483647}}
	txt := markerRR(mark, alias)
	if len(txt.(*dns.TXT).Txt) != 2 {
		t.Fatal("expected split marker")
	}
	a := testServer(t, func(q, r *dns.Msg) {
		authority(t, q, r, []dns.RR{businessRR(host, alias.Value), txt})
		if q.Question[0].Qtype == dns.TypeA {
			r.Answer = append(r.Answer, businessRR(dns.Fqdn(alias.Data), first.Value))
		}
		if q.Question[0].Qtype == dns.TypeAAAA {
			// A negative answer after following the alias does not mean
			// that the alias owner is absent.
			r.Rcode = dns.RcodeNameError
			r.Ns = []dns.RR{parseRR(t, "example.org. 60 IN SOA ns.example.org. host.example.org. 1 2 3 4 5")}
		}
	})
	v, err := a.Read(t.Context(), host)
	if err != nil || !slices.Equal(v.Members, []p.Member{alias}) {
		t.Fatalf("read %+v: %v", v, err)
	}
}

func TestOwnerExistenceAcrossQueries(t *testing.T) {
	for _, mode := range []string{"absent", "only TXT", "appears after NS"} {
		t.Run(mode, func(t *testing.T) {
			a := testServer(t, func(q, r *dns.Msg) {
				var records []dns.RR
				switch mode {
				case "only TXT":
					records = []dns.RR{parseRR(t, host+` 60 IN TXT "manual"`)}
				case "appears after NS":
					if q.Question[0].Qtype != dns.TypeNS {
						records = []dns.RR{businessRR(host, first.Value)}
					}
				}
				authority(t, q, r, records)
			})
			v, err := a.Read(t.Context(), host)
			if mode == "appears after NS" {
				if err == nil {
					t.Fatal("combined NXDOMAIN with a later positive answer")
				}
			} else if err != nil || v.Conflict != "" || len(v.Members) != 0 {
				t.Fatalf("expected consistent empty view, got %+v, %v", v, err)
			}
		})
	}
}

func TestAmbiguousOrBrokenObservations(t *testing.T) {
	for _, mode := range []string{"duplicate proof", "duplicate value", "orphan", "malformed", "inconsistent TTL", "alias", "wildcard", "delegation", "marker delegation", "referral", "recursive", "foreign SOA", "empty negative"} {
		t.Run(mode, func(t *testing.T) {
			records := []dns.RR{businessRR(host, first.Value), markerRR(mark, first)}
			extra := ""
			switch mode {
			case "duplicate proof":
				records = append(records, businessRR(host, second.Value))
				extra = mark + " 60 IN TXT \"v1 A 192.0.2.2 first\""
			case "duplicate value":
				extra = mark + " 60 IN TXT \"v1 A 192.0.2.1 other\""
			case "orphan":
				extra = mark + " 60 IN TXT \"v1 A 192.0.2.3 missing\""
			case "malformed":
				extra = mark + " 60 IN TXT \"bad\""
			case "inconsistent TTL":
				extra = host + " 120 IN A 192.0.2.2"
			case "alias":
				extra = host + " 60 IN CNAME other.example.org."
			case "wildcard":
				extra = "*.eu.example.org. 60 IN A 192.0.2.3"
			case "delegation":
				extra = "eu.example.org. 60 IN NS ns.example.org."
			case "marker delegation":
				extra = "eu._portolan.example.org. 60 IN NS ns.example.org."
			}
			if extra != "" {
				records = append(records, parseRR(t, extra))
			}
			a := testServer(t, func(q, r *dns.Msg) {
				authority(t, q, r, records)
				if q.Question[0].Qtype != dns.TypeAAAA {
					return
				}
				switch mode {
				case "referral":
					r.Ns = []dns.RR{parseRR(t, "eu.example.org. 60 IN NS ns.example.org.")}
				case "recursive":
					r.Authoritative = false
				case "foreign SOA":
					r.Ns[0].Header().Name = "eu.example.org."
				case "empty negative":
					r.Ns = nil
				}
			})
			v, err := a.Read(t.Context(), host)
			if err == nil && v.Conflict == "" {
				t.Fatalf("accepted %+v", v)
			}
		})
	}
}

func TestPositiveAuthority(t *testing.T) {
	const foreign = "other.test. 60 IN SOA ns.other.test. host.other.test. 1 2 3 4 5"
	for _, test := range []struct {
		name              string
		query             uint16
		answer, authority string
		code              int
		valid             bool
	}{
		{"direct CNAME NXDOMAIN", dns.TypeCNAME, "CNAME elsewhere.other.test.", "example.org. 60 IN SOA ns.example.org. host.example.org. 1 2 3 4 5", dns.RcodeNameError, false},
		{"direct CNAME foreign SOA", dns.TypeCNAME, "CNAME elsewhere.other.test.", foreign, dns.RcodeSuccess, false},
		{"address referral", dns.TypeA, "A 192.0.2.1", "eu.example.org. 60 IN NS ns.example.org.", dns.RcodeSuccess, false},
		{"address foreign SOA", dns.TypeA, "A 192.0.2.1", foreign, dns.RcodeSuccess, false},
		{"address apex NS", dns.TypeA, "A 192.0.2.1", "example.org. 60 IN NS ns.example.org.", dns.RcodeSuccess, true},
		{"followed negative", dns.TypeA, "CNAME elsewhere.other.test.", foreign, dns.RcodeNameError, true},
		{"followed referral", dns.TypeAAAA, "CNAME elsewhere.other.test.", "other.test. 60 IN NS ns.other.test.", dns.RcodeSuccess, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			a := testServer(t, func(q, r *dns.Msg) {
				r.Answer = []dns.RR{parseRR(t, host+" 60 IN "+test.answer)}
				r.Ns = []dns.RR{parseRR(t, test.authority)}
				r.Rcode = test.code
			})
			rr, _, err := a.query(t.Context(), host, test.query)
			if (err == nil) != test.valid || test.valid && len(rr) != 1 {
				t.Fatalf("got %v, error %v", rr, err)
			}
		})
	}
}
