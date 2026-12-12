package integration

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
)

// markerTarget models the commit boundary, including a crash after the
// remote commit but before the local receipt. Wire checks live in rfc2136.
type markerTarget struct {
	*target
	crash, drop, occupied bool
	last                  pub.Change
}

func (a *markerTarget) Adopt(ctx context.Context, c pub.Change) pub.Result { return a.Write(ctx, c) }
func (a *markerTarget) Write(_ context.Context, c pub.Change) pub.Result {
	a.last = c
	a.writes++
	if a.drop {
		return pub.Result{Status: pub.Unknown, Reason: "lost before commit"}
	}
	if a.occupied && c.Want != nil && c.Want.Type == "CNAME" {
		return pub.Result{Status: pub.Conflict, Reason: "name occupied"}
	}
	ms := a.records[c.Host]
	ms = slices.DeleteFunc(ms, func(m pub.Member) bool { return m.ID == c.ID })
	for n, m := range ms {
		if v := c.Approved[m.ID]; v != nil {
			ms[n].Value = *v
		}
	}
	if c.Want != nil {
		ms = append(ms, pub.Member{ID: c.Proof, Proof: c.Proof, Value: *c.Want})
	}
	a.records[c.Host] = ms
	if a.crash {
		panic("after DNS commit")
	}
	return pub.Result{Status: pub.Verified, ID: c.Proof}
}

func markerLab(t *testing.T) (*lab, *markerTarget) {
	l := setup(t)
	if err := l.db.Close(); err != nil {
		t.Fatal(err)
	}
	l.dbpath = filepath.Join(t.TempDir(), "markers.db")
	v := l.cfg.Platform.Targets["internal"]
	v.Type = "rfc2136"
	l.cfg.Platform.Targets["internal"] = v
	a := &markerTarget{target: l.targets["internal"]}
	l.ad["internal"] = a
	l.open()
	return l, a
}

func manualA(ip string) pub.Member {
	return pub.Member{ID: "manual:A:" + ip, Value: pub.Value{Type: "A", Data: ip, TTL: 60}}
}
func interrupt(t *testing.T, l *lab, a *markerTarget, fn func()) {
	t.Helper()
	a.crash = true
	func() {
		defer func() {
			if recover() != "after DNS commit" {
				t.Fatal("did not interrupt DNS write")
			}
		}()
		fn()
	}()
	a.crash = false
	l.restart()
}

func TestMarkerSlots(t *testing.T) {
	l, a := markerLab(t)
	d := route()
	d.Addresses = []string{"192.0.2.2"}
	a.records[host] = []pub.Member{manualA("192.0.2.3")}
	l.accept(snap(1, d))
	l.run()
	id := a.records[host][1].ID
	d.Addresses = []string{"192.0.2.1", "192.0.2.2"}
	l.accept(snap(2, d))
	l.run()
	l.restart()
	d.Addresses = d.Addresses[1:]
	l.accept(snap(3, d))
	l.run()
	if a.writes != 3 || len(a.records[host]) != 2 || a.records[host][1].ID != id || a.records[host][0] != manualA("192.0.2.3") {
		t.Fatal(a.records, a.writes)
	}
}

func TestMarkerCollision(t *testing.T) {
	for _, adopt := range []bool{false, true} {
		l, a := markerLab(t)
		d := route()
		d.Addresses = []string{"192.0.2.1"}
		l.accept(snap(1, d))
		l.run()
		old := a.records[host][0]
		d.Addresses = []string{"192.0.2.2"}
		a.records[host] = append(a.records[host], manualA(d.Addresses[0]))
		l.accept(snap(2, d))
		r := l.run()
		var candidate plan.Step
		for _, s := range r.Steps {
			if s.Action == "adopt" {
				candidate = s
			}
		}
		if candidate.MemberID != "manual:A:192.0.2.2" || a.writes != 1 || a.records[host][0] != old {
			t.Fatal(r)
		}
		if adopt {
			token := controller.Confirmation(candidate)
			a.records[host][1].TTL++
			if l.engine.Adopt(l.ctx, token) == nil {
				t.Fatal("stale adoption")
			}
			a.records[host][1].TTL--
			interrupt(t, l, a, func() { _ = l.engine.Adopt(l.ctx, token) })
			l.run()
			if a.writes != 3 || len(a.records[host]) != 1 || a.records[host][0].Proof == old.Proof || a.records[host][0].Proof == "" {
				t.Fatal(a.records)
			}
		}
		l.accept(snap(3))
		l.run()
		if adopt && len(a.records[host]) != 0 || !adopt && !slices.Equal(a.records[host], []pub.Member{manualA("192.0.2.2")}) {
			t.Fatal(a.records)
		}
	}
}

func TestMarkerRecovery(t *testing.T) {
	for _, fault := range []string{"missing", "rebound", "foreign", "residual", "intact"} {
		t.Run(fault, func(t *testing.T) {
			l, a := markerLab(t)
			d := route()
			d.Addresses = []string{"192.0.2.1"}
			l.accept(snap(1, d))
			interrupt(t, l, a, func() { l.run() })
			l.run()
			if a.writes != 1 {
				t.Fatal("replayed create")
			}
			d.Addresses = []string{"192.0.2.2"}
			l.accept(snap(2, d))
			interrupt(t, l, a, func() { l.run() })
			switch fault {
			case "residual":
				a.records[host] = append(a.records[host], manualA("192.0.2.1"))
			case "missing":
				a.records[host][0] = manualA("192.0.2.2")
			case "rebound":
				a.records[host][0].Data = "192.0.2.3"
			case "foreign":
				a.records[host][0].ID = "other"
				a.records[host][0].Proof = "other"
			}
			l.accept(snap(3))
			if fault == "intact" {
				interrupt(t, l, a, func() { l.run() })
				if r := l.run(); len(r.Steps) != 0 || a.writes != 3 {
					t.Fatal(r)
				}
			} else {
				l.run()
				l.restart()
				if s := l.step("internal", "A"); s.Action != "conflict" || a.writes != 2 {
					t.Fatal(s)
				}
			}
		})
	}
}

func TestMarkerAliasMigration(t *testing.T) {
	l, a := markerLab(t)
	d := route()
	l.accept(snap(1, d))
	l.run()
	a.occupied = true // hidden TXT or MX
	l.policy(func(p *plan.Policy) {
		p.Targets["internal"] = plan.Options{Record: &plan.Record{Mode: "cname", Target: "edge.example.net"}}
	})
	l.run()
	if a.writes != 2 || l.step("internal", "CNAME").Action != "conflict" || l.step("internal", "A").Action != "conflict" {
		t.Fatal(a.records)
	}
	l.accept(snap(2))
	l.run()
	l.accept(snap(3, d))
	l.run()
	if len(a.records[host]) != 0 || l.step("internal", "CNAME").Last.Status != pub.Conflict {
		t.Fatal(a.records)
	}
	a.occupied = false
	l.run()
	if l.step("internal", "CNAME").Action != "none" {
		t.Fatal(a.records)
	}
	l.policy(func(p *plan.Policy) { p.Targets["internal"] = plan.Options{} })
	l.run()
	if len(a.records[host]) != 2 || l.step("internal", "AAAA").Action != "none" {
		t.Fatal(a.records)
	}
}

func TestMarkerAdoptionRequiresFreshConfirmation(t *testing.T) {
	l, a := markerLab(t)
	d := route()
	d.Addresses = []string{"192.0.2.1"}
	a.records[host] = []pub.Member{manualA(d.Addresses[0])}
	l.accept(snap(1, d))
	l.run()
	token := controller.Confirmation(l.step("internal", "A"))
	if a.writes != 0 {
		t.Fatal("claimed by value")
	}
	a.drop = true
	if l.engine.Adopt(l.ctx, token) == nil {
		t.Fatal("unknown outcome reported as success")
	}
	l.restart()
	a.drop = false
	if l.engine.Adopt(l.ctx, token) == nil || a.writes != 1 {
		t.Fatal("stale approval replayed")
	}
	if err := l.engine.Adopt(l.ctx, controller.Confirmation(l.step("internal", "A"))); err != nil {
		t.Fatal(err)
	}
	a.records[host][0] = manualA(d.Addresses[0])
	l.accept(snap(2))
	l.restart()
	l.run()
	if l.step("internal", "A").Action != "conflict" || a.writes != 2 {
		t.Fatal("forgot unmarked member")
	}
}

func ttlPolicy(l *lab, mode string, ttl int) {
	l.policy(func(p *plan.Policy) { p.Mode = mode; p.Targets["internal"] = plan.Options{TTL: &ttl} })
}

func TestMarkerTTL(t *testing.T) {
	for _, crash := range []bool{false, true} {
		l, a := markerLab(t)
		d := route()
		d.Addresses = []string{"192.0.2.1", "192.0.2.2", "2001:db8::1"}
		l.accept(snap(1, d))
		l.run()
		ttlPolicy(l, "manual", 120)
		r := l.run()
		var token string
		for _, s := range r.Steps {
			if s.Target == "internal" && s.Type == "A" {
				if s.RRset != "internal/"+host+"/A" || controller.Confirmation(s) == "" || token != "" && token != controller.Confirmation(s) {
					t.Fatal(s)
				}
				token = controller.Confirmation(s)
			}
		}
		if a.writes != 3 || token == "" {
			t.Fatal(r)
		}
		shared := d
		shared.Object = "fxep/alias"
		l.accept(snap(2, d, shared))
		if _, err := l.engine.Run(l.ctx, token); err == nil || a.writes != 3 {
			t.Fatal("reference change did not invalidate group")
		}
		token = controller.Confirmation(l.step("internal", "A"))
		apply := func() {
			if _, err := l.engine.Run(l.ctx, token); err != nil {
				t.Fatal(err)
			}
		}
		if crash {
			interrupt(t, l, a, apply)
			l.run()
		} else {
			apply()
		}
		if a.writes != 4 || len(a.last.Approved) != 2 {
			t.Fatal(a.last)
		}
		for _, m := range a.records[host] {
			if m.Type == "A" && m.TTL != 120 || m.Type == "AAAA" && m.TTL != 60 {
				t.Fatal(a.records)
			}
		}
		if _, err := l.engine.Run(l.ctx, token); err == nil {
			t.Fatal("replayed group")
		}
	}
}

func TestMarkerTTLWithMembership(t *testing.T) {
	l, a := markerLab(t)
	d := route()
	d.Addresses = []string{"192.0.2.1", "192.0.2.2"}
	l.accept(snap(1, d))
	l.run()
	d.Addresses = []string{"192.0.2.2", "192.0.2.3"}
	l.accept(snap(2, d))
	ttlPolicy(l, "auto", 120)
	if s := l.step("internal", "A"); s.Want.TTL != 60 || s.Want.Data != "192.0.2.3" {
		t.Fatal(s)
	}
	l.run()
	if a.writes != 4 || len(a.last.Approved) != 2 || a.last.Want.TTL != 120 {
		t.Fatal(a.last)
	}
	extra := manualA("192.0.2.4")
	extra.TTL = 120
	a.records[host] = append(a.records[host], extra)
	ttlPolicy(l, "auto", 180)
	l.run()
	if a.writes != 4 || l.step("internal", "A").Action != "conflict" {
		t.Fatal("mixed ownership")
	}
	l.accept(snap(3))
	l.run()
	if !slices.Equal(a.records[host], []pub.Member{extra}) {
		t.Fatal(a.records)
	}
}

func TestMarkerDependencyAndTransfer(t *testing.T) {
	l, a := markerLab(t)
	l.policy(func(p *plan.Policy) { p.Targets["internal"] = plan.Options{DependsOn: "edge"} })
	d := route()
	l.accept(snap(1, d))
	l.engine.Plan(l.ctx)
	if a.writes != 0 {
		t.Fatal("plan wrote DNS")
	}
	l.targets["edge"].pending = true
	l.run()
	if a.writes != 0 {
		t.Fatal("unverified dependency")
	}
	l.targets["edge"].pending = false
	l.run()
	a.records[host] = nil
	l.run()
	if a.writes != 4 {
		t.Fatal("missing dual-stack drift repair")
	}
	l.bind("other", d.Gateway, "sea-edge")
	shared := d
	shared.Object = "fxep/alias"
	other := snap(1, d, shared)
	other.Source = "other"
	l.accept(other)
	if err := l.engine.Transfer(l.ctx, plan.Logical(plan.Claim{Source: "sea", Declaration: d}), "sea", "other"); err != nil {
		t.Fatal(err)
	}
	l.run()
	other.Version++
	other.Ready = other.Ready[:1]
	l.accept(other)
	l.run()
	if a.writes != 4 {
		t.Fatal("rewrote transferred or shared members")
	}
	other.Version++
	other.Ready = nil
	l.accept(other)
	l.run()
	if a.writes != 6 || len(a.records[host]) != 0 {
		t.Fatal("did not revoke last reference")
	}
}

func TestMarkerConfirmationOutput(t *testing.T) {
	l, a := markerLab(t)
	d := route()
	d.Addresses = []string{"192.0.2.1", "192.0.2.2"}
	l.accept(snap(1, d))
	l.run()
	ttlPolicy(l, "manual", 120)
	api := controller.API{Engine: l.engine}
	api.SetTokens(map[string]string{"fixture": "@admin"})
	req := httptest.NewRequest("GET", "/plan", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	w := httptest.NewRecorder()
	api.ServeHTTP(w, req)
	var out controller.Output
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	token := out.Confirmations["internal/"+host+"/A"]
	if token == "" || len(out.Confirmations) != 1 {
		t.Fatal("expected one group confirmation", out.Confirmations)
	}
	l.policy(func(p *plan.Policy) {
		opt := p.Targets["internal"]
		opt.Record = &plan.Record{Mode: "address", Source: "platform", Addresses: d.Addresses}
		p.Targets["internal"] = opt
	})
	if _, err := l.engine.Run(l.ctx, token); err == nil || a.writes != 2 {
		t.Fatal("policy source change did not expire approval")
	}
	token = controller.Confirmation(l.step("internal", "A"))
	a.drop = true
	if _, err := l.engine.Run(l.ctx, token); err == nil || !strings.Contains(err.Error(), "lost before commit") {
		t.Fatal("missing DNS failure", err)
	}
	a.drop = false
	l.restart()
	if _, err := l.engine.Run(l.ctx, token); err == nil || a.writes != 3 {
		t.Fatal("replayed lost group approval")
	}
}

func TestMarkerCollisionWithAdditionalChange(t *testing.T) {
	l, a := markerLab(t)
	d := route()
	d.Addresses = []string{"192.0.2.1"}
	l.accept(snap(1, d))
	l.run()
	original := a.records[host][0]
	a.records[host] = append(a.records[host], manualA("192.0.2.2"))
	d.Addresses = []string{"192.0.2.2", "192.0.2.3"}
	l.accept(snap(2, d))
	l.run()
	if !slices.Contains(a.records[host], original) {
		t.Fatal("old member replaced before explicit adoption")
	}
}

func TestMarkerFailureLeavesIndependentTargetsRunning(t *testing.T) {
	l, a := markerLab(t)
	d := route()
	d.Addresses = []string{"192.0.2.1"}
	a.drop = true
	l.accept(snap(1, d))
	l.run()
	s := l.step("internal", "A")
	if s.Last.Status != pub.Unknown || s.Last.Reason == "" || a.writes != 1 {
		t.Fatal("missing or repeated unknown DNS receipt", s)
	}
	if l.step("public", "CNAME").Action != "none" {
		t.Fatal("independent publisher blocked")
	}
	a.drop = false
	l.run()
	if s := l.step("internal", "A"); s.Action != "none" || a.writes != 2 {
		t.Fatal("retry after authoritative preimage", s)
	}
}

func publishedAlias(t *testing.T) (*lab, *markerTarget) {
	t.Helper()
	l, a := markerLab(t)
	l.policy(func(p *plan.Policy) {
		p.Targets["internal"] = plan.Options{Record: &plan.Record{Mode: "cname", Target: "edge.example.net"}}
	})
	l.accept(snap(1, route()))
	l.run()
	if len(a.records[host]) != 1 || a.records[host][0].Type != "CNAME" {
		t.Fatal("initial alias not published")
	}
	return l, a
}

func TestMarkerAliasReplacementWaitsForEntrance(t *testing.T) {
	for _, withdraw := range []bool{false, true} {
		l, a := publishedAlias(t)
		l.targets["edge"].pending = true
		l.policy(func(p *plan.Policy) { p.Targets["internal"] = plan.Options{DependsOn: "edge"} })
		l.run()
		if a.writes != 1 || len(a.records[host]) != 1 {
			t.Fatal("alias removed before replacement entrance was verified")
		}
		s := l.step("internal", "CNAME")
		if s.Action != "wait" || !strings.Contains(s.Reason, "edge") {
			t.Fatal(s)
		}
		if withdraw {
			l.accept(snap(2))
			l.run()
			if len(a.records[host]) != 0 {
				t.Fatal("standalone withdrawal blocked")
			}
		} else {
			l.targets["edge"].pending = false
			l.run()
			if len(a.records[host]) != 2 || l.step("internal", "A").Action != "none" || l.step("internal", "AAAA").Action != "none" {
				t.Fatal("dual stack replacement did not resume")
			}
		}
	}
}

func TestMarkerAliasDeleteBindsReplacement(t *testing.T) {
	l, a := publishedAlias(t)
	l.policy(func(p *plan.Policy) { p.Mode = "manual"; p.Targets["internal"] = plan.Options{} })
	old := controller.Confirmation(l.step("internal", "CNAME"))
	d := route()
	d.Addresses = []string{"192.0.2.1", "2001:db8::99"}
	l.accept(snap(2, d))
	if _, err := l.engine.Run(l.ctx, old); err == nil || a.writes != 1 {
		t.Fatal("old approval removed alias for changed replacement")
	}
	l.restart()
	fresh := controller.Confirmation(l.step("internal", "CNAME"))
	if _, err := l.engine.Run(l.ctx, fresh); err != nil || a.writes != 2 || len(a.records[host]) != 0 {
		t.Fatal("fresh approval must only remove alias", err)
	}
}

func TestMarkerAddressReplacementWaitsForEntrance(t *testing.T) {
	for _, ip := range []string{"2001:db8::1", "192.0.2.3"} {
		t.Run(ip, func(t *testing.T) {
			l, a := markerLab(t)
			l.policy(func(p *plan.Policy) { p.Targets["internal"] = plan.Options{DependsOn: "edge"} })
			d := route()
			d.Addresses = []string{"192.0.2.1", "192.0.2.2"}
			l.accept(snap(1, d))
			l.run()
			original := slices.Clone(a.records[host])
			if len(original) != 2 {
				t.Fatal("missing initial A records")
			}
			l.targets["edge"].pending = true
			d.Addresses = []string{ip}
			l.accept(snap(2, d))
			l.run()
			if !slices.Equal(original, a.records[host]) || a.writes != 2 {
				t.Fatal("deleted addresses before entrance verification")
			}
			l.targets["edge"].pending = false
			l.run()
			if len(a.records[host]) != 1 || a.records[host][0].Data != ip {
				t.Fatal("replacement did not resume")
			}
			l.targets["edge"].pending = true
			l.accept(snap(3))
			l.run()
			if len(a.records[host]) != 0 {
				t.Fatal("independent address withdrawal blocked")
			}
		})
	}
}
