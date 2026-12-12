package controller

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
	"github.com/c1emon/portolan/internal/store"
)

type localTarget struct{ writes int }

func (*localTarget) Types() []string                                { return []string{"A"} }
func (*localTarget) Scope(context.Context) (string, error)          { return "zone", nil }
func (*localTarget) Read(context.Context, string) (pub.View, error) { return pub.View{}, nil }
func (a *localTarget) Write(context.Context, pub.Change) pub.Result {
	a.writes++
	return pub.Result{Status: pub.Verified}
}
func TestCancelAfterSave(t *testing.T) {
	for _, fail := range []bool{false, true} {
		db, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		c, err := Open(db)
		if err != nil {
			t.Fatal(err)
		}
		a := new(localTarget)
		c.adapters = map[string]pub.Adapter{"zone": a}
		c.state.Scopes["zone"] = "zone"
		s := plan.Step{Action: "create", Item: plan.Item{Intent: plan.Intent{Target: "zone", Host: "a.example.org", Type: "A"}, Want: &pub.Value{Type: "A", Data: "192.0.2.1"}}}
		ctx, cancel := context.WithCancel(t.Context())
		c.beforeSend = func() {
			var saved State
			if err := db.Load("controller", &saved); err != nil || saved.Inventory[s.Key()].Last.Status != pub.Unknown {
				t.Fatal("missing pending attempt")
			}
			cancel()
			if fail {
				db.Close()
			}
		}
		c.mu.Lock()
		result, err := c.execute(ctx, s, plan.Report{})
		c.mu.Unlock()
		if result.Status != pub.Rejected || a.writes != 0 || (err != nil) != fail {
			t.Fatal(result, err)
		}
		if fail {
			if _, err := c.Run(t.Context(), ""); err == nil {
				t.Fatal("storage failure ignored")
			}
		} else {
			var saved State
			if err := db.Load("controller", &saved); err != nil || saved.Inventory[s.Key()].Last.Reason != "not dispatched" {
				t.Fatal("unsettled cancellation")
			}
		}
	}
}

func TestQueuedPrincipalRechecked(t *testing.T) {
	c := &Engine{tokens: map[string]string{"old": "@admin"}}
	ctx := context.WithValue(t.Context(), principalKey{}, principal{"old", "@admin"})
	c.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- c.Transfer(ctx, "edge/example.org", "old", "new") }()
	c.tokens = map[string]string{"old": "source"}
	c.mu.Unlock()
	if err := <-done; err != errRevoked {
		t.Fatal(err)
	}
}

type snapshotTarget struct {
	localTarget
	calls int
}

func (a *snapshotTarget) Snapshot(context.Context) (string, func(string) (pub.View, error), error) {
	a.calls++
	return "zone", func(string) (pub.View, error) {
		return pub.View{Members: []pub.Member{{ID: "new", Proof: "mine", Value: pub.Value{Type: "SNI"}}}}, nil
	}, nil
}
func TestReadbackNeverJoinsPriorProbe(t *testing.T) {
	m := newMonitor()
	a := new(snapshotTarget)
	old := &probe{scope: "zone", done: make(chan struct{}), lookup: func(string) (pub.View, error) { return pub.View{}, nil }}
	close(old.done)
	m.probes[keyFor("edge", "", "identity", a)] = old
	i := plan.Item{Intent: plan.Intent{Target: "edge"}, Proof: "mine", Want: &pub.Value{Type: "SNI"}}
	got := m.readback(t.Context(), a, "zone", &i, pub.Result{Status: pub.Written})
	if a.calls != 1 || got.Status != pub.Verified {
		t.Fatal(got.Status, a.calls)
	}
}
