package integration

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
)

type offlineTarget struct{ pub.Adapter }

func (offlineTarget) Scope(context.Context) (string, error) {
	return "", errors.New("temporarily offline")
}

func TestRestartWithOfflineEntrance(t *testing.T) {
	l := setup(t)
	// Reopen after saving the physical bindings, as the CLI does on restart.
	var err error
	l.engine, err = controller.Open(l.db)
	if err != nil {
		t.Fatal(err)
	}
	edge := l.ad["edge"]
	l.ad["edge"] = offlineTarget{edge}
	offline, err := l.engine.StartTargets(l.ctx, l.cfg.Platform, l.ad)
	if err != nil || !slices.Equal(offline, []string{"edge"}) {
		t.Fatalf("startup: %v, %v", offline, err)
	}
	l.accept(snap(1, route()))
	l.run()
	if s := l.step("internal", "A"); s.Action != "none" {
		t.Fatalf("independent DNS stalled: %+v", s)
	}
	if l.targets["edge"].writes != 0 || l.targets["public"].writes != 0 {
		t.Fatal("offline entrance or dependent DNS written")
	}
	l.ad["edge"] = edge
	offline, err = l.engine.StartTargets(l.ctx, l.cfg.Platform, l.ad)
	if err != nil || len(offline) != 0 {
		t.Fatalf("retry: %v, %v", offline, err)
	}
	l.run()
	if s := l.step("public", "CNAME"); s.Action != "none" {
		t.Fatalf("dependent DNS did not resume: %+v", s)
	}
}

func TestRetiredTargetState(t *testing.T) {
	for _, kind := range []string{"managed", "pending", "migration", "binding-only"} {
		t.Run(kind, func(t *testing.T) {
			l := setup(t)
			state := stateOf(t, l)
			const id = "old-view"
			state.Bindings[id] = "oxidns|oxidns/device|example.com|private"
			state.Scopes[id] = "oxidns/device"
			item := plan.Item{Intent: plan.Intent{Target: id, Host: host, Type: "A"}, RemoteID: "old-record"}
			switch kind {
			case "managed":
				state.Inventory[item.Key()] = item
			case "pending":
				delete(state.Bindings, id)
				item.RemoteID = ""
				item.Last.Status = pub.Written
				item.Action = "verify"
				state.Inventory[item.Key()] = item
			case "migration":
				delete(state.Scopes, id)
				state.Migrations[plan.Group(id, host)] = []plan.Item{item}
			}
			if err := l.db.Save("controller", state); err != nil {
				t.Fatal(err)
			}
			engine, err := controller.Open(l.db)
			if kind != "binding-only" {
				if engine != nil || err == nil || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), "previous version") {
					t.Fatalf("unexpected startup result %v", err)
				}
				if !reflect.DeepEqual(state, stateOf(t, l)) {
					t.Fatal("rejected state was modified")
				}
				for _, a := range l.targets {
					if a.writes != 0 {
						t.Fatal("unexpected mutation")
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			l.engine = engine
			l.configure()
			l.accept(snap(1, route()))
			l.run()
			if l.targets["public"].writes != 1 {
				t.Fatal("unrelated publisher blocked")
			}
			l.cfg.Platform.Targets[id] = l.cfg.Platform.Targets["public"]
			l.ad[id] = &target{scope: "cloudflare/another-zone", types: l.ad["public"].Types()}
			if _, err := engine.StartTargets(l.ctx, l.cfg.Platform, l.ad); err == nil || !strings.Contains(err.Error(), id) {
				t.Fatalf("retired ID rebound: %v", err)
			}
			saved := stateOf(t, l)
			if saved.Bindings[id] != state.Bindings[id] || saved.Scopes[id] != state.Scopes[id] {
				t.Fatal("historical binding lost")
			}
		})
	}
}

func TestRetiredScopeRejectsOfflineReuse(t *testing.T) {
	l := setup(t)
	state := stateOf(t, l)
	const id = "old-view"
	state.Scopes[id] = "oxidns/device"
	if err := l.db.Save("controller", state); err != nil {
		t.Fatal(err)
	}
	engine, err := controller.Open(l.db)
	if err != nil {
		t.Fatal(err)
	}
	l.cfg.Platform.Targets[id] = l.cfg.Platform.Targets["public"]
	l.ad[id] = offlineTarget{l.ad["public"]}
	if _, err := engine.StartTargets(l.ctx, l.cfg.Platform, l.ad); err == nil || !strings.Contains(err.Error(), id) {
		t.Fatalf("offline reuse of retired ID: %v", err)
	}
	if !reflect.DeepEqual(state, stateOf(t, l)) {
		t.Fatal("rejected configuration changed persisted state")
	}
}
