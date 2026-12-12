package rfc2136

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

const zone = "example.org."
const key = "publisher.example.org."
const credential = "dGVzdC1maXh0dXJl"

func testServer(t *testing.T, reply func(*dns.Msg, *dns.Msg)) *Adapter {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &dns.Server{Listener: l, TsigSecret: map[string]string{key: credential}, MsgAcceptFunc: func(dns.Header) dns.MsgAcceptAction { return dns.MsgAccept }, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		if q.RecursionDesired || q.IsTsig() == nil || w.TsigStatus() != nil || q.IsTsig().Algorithm != dns.HmacSHA256 {
			t.Error("expected signed nonrecursive request")
			return
		}
		r := new(dns.Msg).SetReply(q)
		r.Authoritative = true
		r.SetTsig(key, dns.HmacSHA256, 300, time.Now().Unix())
		reply(q, r)
		if sig := r.IsTsig(); sig != nil && sig.OtherData == "bad" {
			sig.OtherData = ""
			wire, _, err := dns.TsigGenerate(r, credential, "", false)
			if err != nil {
				t.Error(err)
				return
			}
			if _, err = w.Write(wire); err != nil {
				t.Error(err)
			}
			return
		}
		if r.Response {
			if err := w.WriteMsg(r); err != nil {
				t.Errorf("reply: %v", err)
			}
		}
	})}
	ready := make(chan struct{})
	server.NotifyStartedFunc = func() { close(ready) }
	go func() {
		if err := server.ActivateAndServe(); err != nil {
			t.Errorf("listener: %v", err)
		}
	}()
	<-ready
	t.Cleanup(func() {
		if err := server.Shutdown(); err != nil {
			t.Error(err)
		}
	})
	a, err := New(l.Addr().String(), zone, key, "test", credential)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func parseRR(t *testing.T, s string) dns.RR {
	t.Helper()
	rr, err := dns.NewRR(s)
	if err != nil {
		t.Error(err)
	}
	return rr
}

func authority(t *testing.T, q, r *dns.Msg, records []dns.RR) {
	question := q.Question[0]
	soa := parseRR(t, "example.org. 60 IN SOA ns.example.org. host.example.org. 1 2 3 4 5")
	if question.Name == zone && question.Qtype == dns.TypeSOA {
		r.Answer = []dns.RR{soa}
		return
	}
	if question.Name == "_portolan-id."+zone && question.Qtype == dns.TypeTXT {
		r.Answer = []dns.RR{parseRR(t, `_portolan-id.example.org. 60 IN TXT "test"`)}
		return
	}
	r.Rcode = dns.RcodeNameError
	for _, rr := range records {
		h := rr.Header()
		if h.Name != question.Name {
			continue
		}
		r.Rcode = dns.RcodeSuccess
		if h.Rrtype == question.Qtype || h.Rrtype == dns.TypeCNAME {
			r.Answer = append(r.Answer, rr)
		}
	}
	if len(r.Answer) == 0 {
		r.Ns = []dns.RR{soa}
	}
}

func TestIdentityAndTransport(t *testing.T) {
	for _, mode := range []string{"valid", "unsigned", "wrong MAC", "wrong class", "wrong TTL", "opcode", "question", "missing question", "timeout", "recursive", "identity", "wildcard identity", "missing SOA", "referral", "wrong zone", "rcode"} {
		t.Run(mode, func(t *testing.T) {
			a := testServer(t, func(q, r *dns.Msg) {
				authority(t, q, r, nil)
				switch mode {
				case "unsigned":
					r.Extra = nil
				case "wrong MAC":
					r.IsTsig().OtherData = "bad"
				case "wrong class":
					r.IsTsig().Hdr.Class = dns.ClassINET
				case "wrong TTL":
					r.IsTsig().Hdr.Ttl = 60
				case "wildcard identity":
					authority(t, q, r, []dns.RR{parseRR(t, `*.example.org. 60 IN TXT "test"`)})
				case "opcode":
					r.Opcode = dns.OpcodeNotify
				case "question":
					r.Question[0].Qtype = dns.TypeA
				case "missing question":
					r.Question = nil
				case "timeout":
					r.Response = false
				case "recursive":
					r.Authoritative = false
				case "identity":
					if q.Question[0].Qtype == dns.TypeTXT {
						r.Answer[0].(*dns.TXT).Txt = []string{"wrong"}
					}
				case "missing SOA":
					r.Answer = nil
				case "referral":
					r.Answer = nil
					r.Ns = []dns.RR{parseRR(t, "example.org. IN NS ns.example.org.")}
				case "wrong zone":
					r.Answer = nil
					r.Ns = []dns.RR{parseRR(t, "org. IN SOA ns.org. host.org. 1 2 3 4 5")}
				case "rcode":
					r.Rcode = dns.RcodeRefused
				}
			})
			if mode == "timeout" {
				a.client.Timeout = 30 * time.Millisecond
			}
			scope, err := a.Scope(t.Context())
			if mode == "valid" {
				if err != nil || scope != "rfc2136/example.org/test" {
					t.Fatalf("scope %s: %v", scope, err)
				}
			} else if err == nil || strings.Contains(err.Error(), credential) {
				t.Fatalf("expected sanitized error, got %v", err)
			}
		})
	}
}

func TestConfig(t *testing.T) {
	for _, bad := range []string{"", "bad!", credential + "\n"} {
		if _, err := New("ns:53", zone, key, "test", bad); err == nil {
			t.Fatal("invalid credential accepted")
		}
	}
	for _, owner := range []string{"otherexample.org", "_portolan.example.org", "a._portolan-id.example.org", "*.example.org", strings.Repeat("aaa.", 59) + zone} {
		if err := ValidateHost(owner, zone); err == nil {
			t.Errorf("accepted %q", owner)
		}
	}
	a, err := New("localhost:53", zone, key, "test", credential)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = a.Scope(ctx); err == nil {
		t.Error("ignored cancellation")
	}
}
