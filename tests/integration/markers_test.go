package integration

import (
	"context"
	"path/filepath"
	"slices"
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
	for _, fault := range []string{"missing", "rebound", "foreign", "intact"} {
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
