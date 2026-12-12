package integration

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
)

func TestCleanupWithInvalidRFC2136Target(t *testing.T) {
	for _, invalidAtStart := range []bool{false, true} {
		l := setup(t)
		if invalidAtStart {
			l.policy(func(p *plan.Policy) {
				p.Targets["internal"] = plan.Options{Record: &plan.Record{Mode: "cname", Target: host}}
			})
		}
		d := route()
		l.accept(snap(1, d))
		l.run()
		l.cfg.Platform.Policies["review"] = plan.Policy{Mode: "manual", Targets: map[string]plan.Options{"edge": {}, "internal": {Record: &plan.Record{Mode: "cname", Target: host}}}}
		l.cfg.Platform.Bindings[0].AllowedPolicies = []string{"sea-edge", "review"}
		l.configure()
		d.Policy = "review"
		d.Addresses = []string{"192.0.2.3"}
		l.accept(snap(2, d))
		if l.step("edge", "SNI").Mode != "manual" || l.step("public", "CNAME").Mode != "manual" {
			t.Fatal("isolated RFC error relaxed cleanup")
		}
		l.accept(snap(3))
		l.restart()
		l.run()
		for id, a := range l.targets {
			if invalidAtStart && id == "internal" {
				if a.writes != 0 {
					t.Fatal("invalid owner written")
				}
				continue
			}
			if len(a.records[host]) == 0 || a.writes != len(a.records[host]) {
				t.Fatal(id, "unapproved cleanup")
			}
		}
	}
}

func TestRejectedTargetKeepsManualCleanup(t *testing.T) {
	l := setup(t)
	d := route()
	l.accept(snap(1, d))
	l.run()
	l.policy(func(p *plan.Policy) { p.Mode = "manual" })
	l.cfg.Platform.Policies["bad"] = plan.Policy{Mode: "auto", Targets: map[string]plan.Options{"edge": {}, "internal": {Record: &plan.Record{Mode: "cname", Target: host}}}}
	l.cfg.Platform.Bindings[0].AllowedPolicies = []string{"sea-edge", "bad"}
	l.configure()
	d.Policy = "bad"
	l.accept(snap(2, d))
	l.accept(snap(3))
	l.restart()
	before := l.targets["internal"].writes
	l.run()
	if l.targets["internal"].writes != before || l.step("internal", "A").Mode != "manual" {
		t.Fatal("rejected target inherited automatic cleanup")
	}
	if len(l.targets["edge"].records[host]) != 0 {
		t.Fatal("valid target did not clean up")
	}
	token := controller.Confirmation(l.step("internal", "A"))
	l.restart()
	if token != controller.Confirmation(l.step("internal", "A")) {
		t.Fatal("settled sibling policy changed approval on restart")
	}
}

func edgeOnly(p *plan.Policy) { p.Targets = map[string]plan.Options{"edge": {}} }
func TestSharedCleanupBetweenSnapshots(t *testing.T) {
	for _, changed := range []bool{false, true} {
		for _, persisted := range []bool{false, true} {
			l := setup(t)
			l.policy(edgeOnly)
			d := route()
			l.accept(snap(1, d))
			l.run()
			review := plan.Policy{Mode: "manual"}
			edgeOnly(&review)
			if persisted {
				review.Mode = "auto"
			}
			l.cfg.Platform.Policies["review"] = review
			l.bind("other", "gw/other", "review")
			d.Gateway = "gw/other"
			if changed {
				d.Addresses = []string{"192.0.2.99"}
			}
			o := snap(1, d)
			o.Source = "other"
			l.accept(o)
			if persisted {
				l.run()
			}
			l.accept(snap(2))
			if persisted {
				review.Mode = "manual"
				l.cfg.Platform.Policies["review"] = review
				l.configure()
			}
			o = snap(2)
			o.Source = "other"
			l.accept(o)
			l.restart()
			l.run()
			s := l.step("edge", "SNI")
			if s.Action != "delete" || s.Mode != "manual" || len(s.Refs) != 1 || s.Refs[0].Source != "other" || l.targets["edge"].writes != 1 {
				t.Fatal("stale cleanup refs", persisted, s.Action, s.Mode)
			}
		}
	}
}

func TestUnownedSharedReferenceABA(t *testing.T) {
	l := setup(t)
	l.policy(edgeOnly)
	l.bind("other", "gw/other", "sea-edge")
	edge := l.targets["edge"]
	edge.unknown = true
	edge.loseProof = true
	l.accept(snap(1, route()))
	l.run()
	l.accept(snap(2))
	token := controller.Confirmation(l.step("edge", "SNI"))
	d := route()
	d.Gateway = "gw/other"
	o := snap(1, d)
	o.Source = "other"
	l.accept(o)
	o = snap(2)
	o.Source = "other"
	l.accept(o)
	l.restart()
	if l.engine.ResolveUnowned(l.ctx, token) == nil {
		t.Fatal("stale resolution accepted")
	}
	fresh := controller.Confirmation(l.step("edge", "SNI"))
	if err := l.engine.ResolveUnowned(l.ctx, fresh); err != nil || edge.writes != 1 {
		t.Fatal("fresh resolution failed", err)
	}
}

func publicAddresses(l *lab, ips ...string) {
	l.policy(func(p *plan.Policy) {
		p.Targets = map[string]plan.Options{"public": {Record: &plan.Record{Mode: "address", Source: "platform", Addresses: ips}}}
	})
}
func TestExclusiveConflictFreezesSiblings(t *testing.T) {
	l := setup(t)
	cf := l.targets["public"]
	publicAddresses(l, "192.0.2.1", "2001:db8::1")
	l.accept(snap(1, route()))
	l.run()
	cf.records[host][0].Proof = "foreign"
	l.policy(func(p *plan.Policy) { p.Targets["public"] = plan.Options{} })
	l.run()
	if len(cf.records[host]) != 2 || cf.writes != 2 {
		t.Fatal("partial migration despite conflicting proof")
	}
}

type wrongReceipt struct{ *target }

func (a wrongReceipt) Write(_ context.Context, c pub.Change) pub.Result {
	a.writes++
	return pub.Result{Status: pub.Written, ID: "different"}
}
func TestWrongReceiptCannotReleaseAdoption(t *testing.T) {
	l := setup(t)
	cf := l.targets["public"]
	publicAddresses(l, "192.0.2.1")
	l.ad["public"] = wrongReceipt{cf}
	l.policy(func(p *plan.Policy) { p.Mode = "manual" })
	l.accept(snap(1, route()))
	cf.records[host] = []pub.Member{{ID: "hand", Value: *l.step("public", "A").Want}}
	if err := l.engine.Adopt(l.ctx, controller.Confirmation(l.step("public", "A"))); err != nil {
		t.Fatal(err)
	}
	l.accept(snap(2))
	s := l.step("public", "A")
	r, err := l.engine.Run(l.ctx, controller.Confirmation(s))
	if err == nil || r.Receipt == nil || r.Receipt.Result.Status != pub.Conflict || stateOf(t, l).Inventory[s.Key()].RemoteID != "hand" {
		t.Fatal("false deletion receipt")
	}
}

type lostCreate struct{ *target }

func (a lostCreate) Write(_ context.Context, c pub.Change) pub.Result {
	a.writes++
	return pub.Result{Status: pub.Unknown}
}
func TestRecreateUnknownRetainsReservation(t *testing.T) {
	l := setup(t)
	cf := l.targets["public"]
	publicAddresses(l, "192.0.2.1")
	l.accept(snap(1, route()))
	l.run()
	delete(cf.records, host)
	l.ad["public"] = lostCreate{cf}
	l.configure()
	l.run()
	l.restart()
	l.run()
	l.accept(snap(2))
	l.run()
	if cf.writes != 2 || l.step("public", "A").Action != "wait" || len(stateOf(t, l).Inventory) != 1 {
		t.Fatal("duplicate or forgotten recreation")
	}
}

func TestConfirmedMemberPrecedesAdoptedWant(t *testing.T) {
	l := setup(t)
	cf := l.targets["public"]
	publicAddresses(l, "192.0.2.3")
	l.accept(snap(1, route()))
	m := pub.Member{ID: "hand", Value: *l.step("public", "A").Want}
	m.Data = "192.0.2.2"
	cf.records[host] = []pub.Member{m}
	adopted := false
	for _, s := range l.engine.Plan(l.ctx).Steps {
		if s.Action == "adopt" {
			if err := l.engine.Adopt(l.ctx, controller.Confirmation(s)); err != nil {
				t.Fatal(err)
			}
			adopted = true
		}
	}
	publicAddresses(l, "192.0.2.2", "192.0.2.3")
	l.run()
	if !adopted || len(cf.records[host]) != 2 || cf.records[host][0] != m || cf.writes != 1 {
		t.Fatal("changed retained member")
	}
}

func TestAdapterRotationReprepares(t *testing.T) {
	l := setup(t)
	l.policy(func(p *plan.Policy) { p.Mode = "manual"; edgeOnly(p) })
	l.accept(snap(1, route()))
	edge := l.targets["edge"]
	a := &preparedTarget{edge, make(chan struct{}), make(chan struct{})}
	l.ad["edge"] = a
	l.configure()
	token := controller.Confirmation(l.step("edge", "SNI"))
	done := make(chan error, 1)
	go func() { _, err := l.engine.Run(l.ctx, token); done <- err }()
	<-a.start
	fresh := *edge
	l.ad["edge"] = &fresh
	l.configure()
	close(a.resume)
	err := <-done
	if err != nil || edge.writes != 0 || fresh.writes != 1 {
		t.Fatal("stale dispatch", err, edge.writes, fresh.writes)
	}
}

func TestRevokedAdminCannotReadPlan(t *testing.T) {
	for _, op := range []string{"apply", "adopt", "resolve-unowned"} {
		l := setup(t)
		l.accept(snap(1, route()))
		api := &controller.API{Engine: l.engine}
		setTokens(l, api, map[string]string{"caller": "@admin"})
		started, resume := make(chan struct{}), make(chan struct{})
		req := httptest.NewRequest("POST", "/"+op, &pausedReader{strings.NewReader(`{"Confirmation":"stale"}`), started, resume})
		req.Header.Set("Authorization", "Bearer caller")
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() { defer close(done); api.ServeHTTP(w, req) }()
		<-started
		setTokens(l, api, map[string]string{"caller": "sea"})
		close(resume)
		<-done
		if w.Code != 403 || strings.TrimSpace(w.Body.String()) != "authorization revoked" {
			t.Fatal(op, "revoked response exposed plan")
		}
	}
}

func TestBindingRestoredBySameVersion(t *testing.T) {
	l := setup(t)
	bindings := l.cfg.Platform.Bindings
	l.cfg.Platform.Bindings = nil
	l.configure()
	s := snap(1, route())
	l.accept(s)
	l.cfg.Platform.Bindings = bindings
	l.configure()
	l.restart()
	if len(l.engine.Plan(l.ctx).Issues) == 0 {
		t.Fatal("pending replay lost diagnostic")
	}
	l.accept(s)
	l.restart()
	if r := l.engine.Plan(l.ctx); len(r.Steps) != 4 || len(r.Issues) != 0 {
		t.Fatal("same version not revalidated")
	}
}

func TestSiblingCleanupConfirmationSurvivesRestart(t *testing.T) {
	l := setup(t)
	l.accept(snap(1, route()))
	l.run()
	l.policy(func(p *plan.Policy) { p.Mode = "manual" })
	l.accept(snap(2))
	token := controller.Confirmation(l.step("public", "CNAME"))
	if _, err := l.engine.Run(l.ctx, controller.Confirmation(l.step("edge", "SNI"))); err != nil {
		t.Fatal(err)
	}
	l.restart()
	if _, err := l.engine.Run(l.ctx, token); err != nil {
		t.Fatal("unrelated deletion expired approval", err)
	}
}

func TestPendingCreateKeepsSlot(t *testing.T) {
	t.Run("cloudflare", func(t *testing.T) {
		l := setup(t)
		cf := l.targets["public"]
		cf.pending = true
		publicAddresses(l, "192.0.2.2")
		l.accept(snap(1, route()))
		l.run()
		old := cf.records[host][0]
		cf.pending = false
		publicAddresses(l, "192.0.2.1", "192.0.2.2")
		l.run()
		if cf.writes != 2 || len(cf.records[host]) != 2 || cf.records[host][0] != old {
			t.Fatal("pending address was reassigned")
		}
	})
	t.Run("rfc2136", func(t *testing.T) {
		l, a := markerLab(t)
		d := route()
		d.Addresses = []string{"192.0.2.1"}
		l.accept(snap(1, d))
		l.run()
		delete(a.records, host)
		a.drop = true
		d.Addresses = []string{"192.0.2.2"}
		l.accept(snap(2, d))
		l.run()
		if a.writes != 2 {
			t.Fatal("recreate fixture")
		}
		l.restart()
		a.drop = false
		d.Addresses = []string{"192.0.2.1", "192.0.2.2"}
		l.accept(snap(3, d))
		r := l.run()
		for _, m := range a.records[host] {
			if m.Data == "192.0.2.2" {
				t.Fatal("repeated pending create")
			}
		}
		for _, s := range r.Steps {
			if s.Target == "internal" && s.Want != nil && s.Want.Data == "192.0.2.2" && s.Action == "wait" {
				return
			}
		}
		t.Fatal("pending creation lost")
	})
}
