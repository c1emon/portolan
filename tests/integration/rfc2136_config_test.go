package integration

import (
	"encoding/base64"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/config"
	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	filesource "github.com/c1emon/portolan/internal/source/file"
	"github.com/c1emon/portolan/internal/store"
	"github.com/miekg/dns"
)

func rfcExample(t *testing.T) config.Controller {
	t.Helper()
	var c config.Controller
	if err := config.Read(filepath.Join("..", "..", "examples", "rfc2136", "controller.json"), &c); err != nil {
		t.Fatal(err)
	}
	return c
}

func fixtureKey(label string) string {
	return base64.StdEncoding.EncodeToString([]byte(strings.Repeat(label, 8)))
}

// Each listener represents a different route to a zone. Only the signed
// identity, not the listener, view label or TSIG key, distinguishes scopes.
func signedExampleZone(t *testing.T, identity, keyName, secret string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	const zone = "apps.example.com."
	soa := &dns.SOA{Hdr: dns.RR_Header{Name: zone, Rrtype: dns.TypeSOA, Class: dns.ClassINET, Ttl: 60}, Ns: "ns.example.com.", Mbox: "admin.example.com.", Serial: 1}
	server := &dns.Server{Listener: ln, TsigSecret: map[string]string{keyName: secret}, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
		if q.IsTsig() == nil || w.TsigStatus() != nil || q.Opcode != dns.OpcodeQuery || q.RecursionDesired || len(q.Question) != 1 {
			t.Error("unexpected unsigned, invalid or mutating request")
			return
		}
		r := new(dns.Msg).SetReply(q)
		r.Authoritative = true
		question := q.Question[0]
		switch {
		case question.Name == zone && question.Qtype == dns.TypeSOA:
			r.Answer = []dns.RR{soa}
		case question.Name == "_portolan-id."+zone && question.Qtype == dns.TypeTXT:
			r.Answer = []dns.RR{&dns.TXT{Hdr: dns.RR_Header{Name: question.Name, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 60}, Txt: []string{identity}}}
		default:
			r.Ns = []dns.RR{soa}
			r.Rcode = dns.RcodeNameError
		}
		r.SetTsig(keyName, dns.HmacSHA256, 300, time.Now().Unix())
		if err := w.WriteMsg(r); err != nil {
			t.Error(err)
		}
	})}
	done := make(chan error, 1)
	go func() { done <- server.ActivateAndServe() }()
	t.Cleanup(func() {
		if err := server.Shutdown(); err != nil {
			t.Error(err)
			return
		}
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return ln.Addr().String()
}

func TestRFC2136ControllerExampleAndReload(t *testing.T) {
	cfg := rfcExample(t)
	conn := cfg.Connections["internal"]
	t.Setenv(cfg.AdminCredential, "admin")
	t.Setenv("PORTOLAN_APPS_TOKEN", "source")
	if _, err := cfg.Tokens(); err != nil {
		t.Fatal(err)
	}
	t.Setenv(conn.CredentialRef, fixtureKey("initial"))
	conn.Server = signedExampleZone(t, conn.Identity, conn.KeyName, fixtureKey("initial"))
	cfg.Connections["internal"] = conn
	ad, err := cfg.Adapters()
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(t.TempDir(), "controller.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	engine, err := controller.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Configure(ctx, cfg.Platform, ad); err != nil {
		t.Fatal(err)
	}
	var agent config.Agent
	if err := config.Read(filepath.Join("..", "..", "examples", "rfc2136", "agent.json"), &agent); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Listen) != 1 || agent.CredentialRef != cfg.SourceCredentials[agent.Source] || agent.Controller != "http://"+cfg.Listen[0] {
		t.Fatal("inconsistent agent configuration")
	}
	snapshot, err := (filesource.Reader{Path: filepath.Join("..", "..", agent.Path), Source: agent.Source}).Read()
	if err != nil {
		t.Fatal(err)
	}
	snapshot.Version = 1
	snapshot.Complete()
	if err := engine.Accept(agent.Source, snapshot); err != nil {
		t.Fatal(err)
	}

	checkPlan := func() {
		t.Helper()
		report := engine.Plan(ctx)
		body, err := json.Marshal(report)
		if err != nil || strings.Contains(string(body), fixtureKey("initial")) || strings.Contains(string(body), fixtureKey("rotated")) {
			t.Fatal("invalid or unsafe plan output")
		}
		want := map[string]string{"A": "192.0.2.25", "AAAA": "2001:db8::25", "CNAME": "wiki.apps.example.com"}
		if len(report.Steps) != 3 || len(report.Issues) != 0 {
			t.Fatalf("unexpected plan: %s", body)
		}
		for _, s := range report.Steps {
			if s.Action != "create" || s.Mode != "manual" || s.Want == nil || s.Want.TTL != 60 || s.Want.Data != want[s.Type] {
				t.Fatalf("unexpected step: %+v", s)
			}
			delete(want, s.Type)
		}
	}
	checkPlan()
	for _, ttl := range []int{0, 2147483648} {
		candidate := rfcExample(t)
		candidate.Platform.Policies["direct"].Targets["internal"] = plan.Options{TTL: &ttl}
		if err := engine.Configure(ctx, candidate.Platform, ad); err == nil {
			t.Fatalf("accepted TTL %d", ttl)
		}
		checkPlan()
	}
	rotated := conn
	rotated.CredentialRef = "PORTOLAN_ROTATED_TSIG"
	rotated.KeyName = "next.example.com."
	t.Setenv(rotated.CredentialRef, fixtureKey("rotated"))
	rotated.Server = signedExampleZone(t, conn.Identity, rotated.KeyName, fixtureKey("rotated"))
	cfg.Connections["internal"] = rotated
	ad, err = cfg.Adapters()
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Configure(ctx, cfg.Platform, ad); err != nil {
		t.Fatal(err)
	}
	checkPlan()

	cfg = rfcExample(t)
	cfg.Connections["internal"] = rotated
	alias := cfg.Platform.Targets["internal"]
	alias.View = "alternate"
	cfg.Platform.Targets["duplicate"] = alias
	cfg.Connections["duplicate"] = conn
	ad, err = cfg.Adapters()
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Configure(ctx, cfg.Platform, ad); err == nil || !strings.Contains(err.Error(), "overlapping") {
		t.Fatalf("duplicate zone: %v", err)
	}

	engine, err = controller.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	cfg = rfcExample(t)
	conn.Identity = "other-zone"
	conn.Server = signedExampleZone(t, conn.Identity, conn.KeyName, fixtureKey("initial"))
	cfg.Connections["internal"] = conn
	ad, err = cfg.Adapters()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.StartTargets(ctx, cfg.Platform, ad); err == nil || !strings.Contains(err.Error(), "changed scope") {
		t.Fatalf("wrong zone after restart: %v", err)
	}
}
