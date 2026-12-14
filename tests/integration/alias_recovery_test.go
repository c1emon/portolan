package integration

import (
	"context"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
)

type lostUpdate struct{ *target }

func (a lostUpdate) Write(context.Context, pub.Change) pub.Result {
	return pub.Result{Status: pub.Unknown}
}
func TestAliasUpdateSettlement(t *testing.T) {
	for _, id := range []string{"internal", "public"} {
		for _, withdraw := range []bool{false, true} {
			l := aliasLab(t)
			if id == "public" {
				delete(l.cfg.Platform.Policies["alias"].Targets, "internal")
			} else {
				delete(l.cfg.Platform.Policies["alias"].Targets, "public")
			}
			l.configure()
			s := aliasDoc(t, 1, "")
			l.accept(s)
			l.run()
			if id == "public" {
				l.ad[id] = lostUpdate{l.targets[id]}
				l.configure()
			} else {
				l.ad[id].(*markerTarget).drop = true
			}
			s.Version++
			s.Ready[0].CNAME = "next.example.org"
			l.accept(s)
			l.run()
			if id == "public" {
				l.ad[id] = l.targets[id]
			} else {
				l.ad[id].(*markerTarget).drop = false
			}
			l.restart()
			l.run()
			step := l.step(id, "CNAME")
			if step.Action != "confirm-update" || step.Mode != "manual" {
				t.Fatal(id, step.Action, step.Reason)
			}
			token := controller.Confirmation(step)
			if withdraw {
				s.Version++
				s.Ready = nil
				l.accept(s)
				l.restart()
				l.run()
				if _, err := l.engine.Run(l.ctx, token); err == nil {
					t.Fatal("confirmation survived withdrawal")
				}
				step = l.step(id, "CNAME")
				if step.Action != "confirm-update" {
					t.Fatal(id, step.Action, step.Reason)
				}
				token = controller.Confirmation(step)
			}
			a := l.targets[id]
			before := a.writes
			original := a.records[aliasHost][0]
			a.records[aliasHost][0].Proof = "changed"
			if _, err := l.engine.Run(l.ctx, token); err == nil {
				t.Fatal("confirmation accepted changed proof")
			}
			a.records[aliasHost][0] = original
			if _, err := l.engine.Run(l.ctx, token); err != nil {
				t.Fatal(id, err)
			}
			if _, err := l.engine.Run(l.ctx, token); err == nil {
				t.Fatal("confirmation replay")
			}
			if a.writes != before {
				t.Fatal("settlement mutated DNS")
			}
			l.restart()
			l.run()
			ms := a.records[aliasHost]
			if withdraw && len(ms) != 0 || !withdraw && (len(ms) != 1 || ms[0].Data != "next.example.org") {
				t.Fatal(id, "failed to reconcile after settlement", withdraw)
			}
		}
	}
}

type firstFail struct {
	*target
	start, release chan struct{}
	failed         bool
}

func (a *firstFail) Write(ctx context.Context, ch pub.Change) pub.Result {
	if !a.failed {
		a.failed = true
		close(a.start)
		select {
		case <-a.release:
		case <-ctx.Done():
		}
		return pub.Result{Status: pub.Rejected, Reason: "not dispatched"}
	}
	return a.target.Write(ctx, ch)
}

func TestAliasCandidateOwnerRelease(t *testing.T) {
	for _, denied := range []bool{false, true} {
		l := aliasLab(t)
		f := &l.cfg.Platform
		f.Policies["first"] = plan.Policy{Mode: "auto", Targets: map[string]plan.Options{"public": {}}}
		f.Bindings[1].AllowedPolicies = append(f.Bindings[1].AllowedPolicies, "first")
		aliasIndex := len(f.Bindings) - 1
		if denied {
			f.Bindings[aliasIndex].AllowedBackends = nil
		}
		b := f.Bindings[1]
		b.Source = "new"
		f.Bindings = append(f.Bindings, b)
		a := &firstFail{target: l.targets["public"], start: make(chan struct{}), release: make(chan struct{})}
		l.ad["public"] = a
		l.configure()
		s := service(1)
		s.Ready[0].Policy = "first"
		l.accept(s)
		l.accept(seaAddress(1, "192.0.2.1", 0))
		ctx, cancel := context.WithTimeout(l.ctx, 10*time.Second)
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() { _, err := l.engine.Run(ctx, ""); done <- err }()
		select {
		case <-a.start:
		case err := <-done:
			t.Fatal("first write never started", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		func() {
			defer close(a.release)
			s.Version++
			s.Ready = nil
			l.accept(s)
			newS := service(1)
			newS.Source = "new"
			l.accept(newS)
			l.accept(aliasDoc(t, 1, inheritFields))
			if len(stateOf(t, l).Sources["nacos"].Candidates) != 1 {
				t.Fatal("expected candidate while first write pending")
			}
		}()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		cancel()
		for range 3 {
			l.run()
		}
		st := stateOf(t, l)
		src := st.Sources["nacos"]
		if st.Owners["edge/"+host] != "new" || len(src.Candidates) != 0 {
			t.Fatal("candidate stuck after owner release")
		}
		if denied {
			if !src.AwaitingReplay || len(src.Issues) == 0 {
				t.Fatal("missing backend denial")
			}
			f.Bindings[aliasIndex].AllowedBackends = []string{"vip"}
			l.restart()
			l.run()
		}
		want := 1
		if denied {
			want = 0
		}
		for _, id := range []string{"public", "internal", "edge"} {
			if len(l.targets[id].records[host]) != 1 || len(l.targets[id].records[aliasHost]) != want {
				t.Fatal(id, "unexpected publication after owner release", denied)
			}
		}
	}
}
