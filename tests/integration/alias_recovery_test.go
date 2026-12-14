package integration

import (
	"context"
	"testing"

	"github.com/c1emon/portolan/internal/controller"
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
