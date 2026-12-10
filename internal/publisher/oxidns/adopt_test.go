package oxidns

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	"github.com/c1emon/portolan/internal/publication"
	p "github.com/c1emon/portolan/internal/publisher"
	"github.com/c1emon/portolan/internal/store"
)

// Both listeners return the same answer even when the old manual rule is
// still serving it. Only a successful reload can distinguish that state.
type migrationRuntime struct {
	*resolver
	manual       string
	manualLoaded bool
	dropReceipt  bool
	afterReload  func()
}

func (r *migrationRuntime) Query(ctx context.Context, host, kind string) ([]string, error) {
	if r.manualLoaded && host == "blog.example" && kind == "A" {
		return []string{"192.0.2.5"}, nil
	}
	return r.resolver.Query(ctx, host, kind)
}
func (r *migrationRuntime) Reload(ctx context.Context) (bool, error) {
	invalid, err := r.resolver.Reload(ctx)
	if err != nil {
		return invalid, err
	}
	b, err := os.ReadFile(r.manual)
	if err != nil {
		return false, err
	}
	r.manualLoaded = len(b) > 0
	if r.afterReload != nil {
		r.afterReload()
	}
	if r.dropReceipt {
		return false, errors.New("reload receipt lost")
	}
	return false, nil
}
func TestExplicitAdoptionVerifiesRuntimeMigration(t *testing.T) {
	a, base := oxi(t)
	dir := filepath.Dir(a.File)
	rr := "blog.example. 60 IN A 192.0.2.5\n"
	manual := filepath.Join(dir, "manual.zone")
	write := func(path, value string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(manual, rr)
	write(a.File, "generation.example. 1 IN TXT \"generation-1\"\n"+rr)
	rt := &migrationRuntime{resolver: base, manual: manual}
	a.ManualZones = []string{manual}
	a.Runtime = rt
	a.Local = rt
	if _, err := rt.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}

	db, err := store.Open(filepath.Join(dir, "controller.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	engine, err := controller.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	f := plan.Platform{Targets: map[string]plan.Target{"internal": {Type: "oxidns", Zone: "example", View: "local", Defaults: plan.Options{Record: &plan.Record{Mode: "address", Source: "backend"}}}}, Policies: map[string]plan.Policy{"private": {Mode: "auto", Targets: map[string]plan.Options{"internal": {}}}}, Bindings: []plan.Binding{{Source: "sea", Gateway: "gw/public", Listener: "https", DefaultPolicy: "private", AllowedPolicies: []string{"private"}}}}
	if err = engine.Configure(t.Context(), f, map[string]p.Adapter{"internal": a}); err != nil {
		t.Fatal(err)
	}
	d := publication.Declaration{Ref: publication.Ref{Host: "blog.example", Object: "app/blog", Parent: "gw/public:https"}, Gateway: "gw/public", Listener: "https", Addresses: []string{"192.0.2.5"}}
	if err = engine.Accept("sea", publication.Snapshot{Source: "sea", Synced: true, Version: 1, Ready: []publication.Declaration{d}}); err != nil {
		t.Fatal(err)
	}
	step := func() plan.Step {
		t.Helper()
		r := engine.Plan(t.Context())
		if len(r.Steps) != 1 {
			t.Fatal(r)
		}
		return r.Steps[0]
	}
	if s := step(); s.Action != "conflict" {
		t.Fatal("manual rule is still on disk", s)
	}
	write(manual, "")
	s := step()
	if s.Action != "adopt" || !rt.manualLoaded || rt.reloads != 1 {
		t.Fatal("preview reloaded or lost stale manual state", s)
	}
	token := controller.Confirmation(s)
	rt.dropReceipt = true
	if err = engine.Adopt(t.Context(), token); err == nil || step().Action != "adopt" || rt.reloads != 2 {
		t.Fatal("lost receipt granted ownership", err, rt.reloads)
	}

	rt.dropReceipt = false
	token = controller.Confirmation(step())
	rt.afterReload = func() { write(manual, rr) }
	if err = engine.Adopt(t.Context(), token); err == nil || step().Action != "conflict" {
		t.Fatal("changed evidence granted ownership", err)
	}
	write(manual, "")
	rt.afterReload = nil
	token = controller.Confirmation(step())
	if err = engine.Adopt(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	if s = step(); s.Action != "none" || rt.manualLoaded || rt.reloads != 4 {
		t.Fatal("adoption did not verify new runtime", s, rt.reloads)
	}
}

type redirectedReload struct {
	Resolver
	reload Runtime
}

func (r redirectedReload) Reload(ctx context.Context) (bool, error) { return r.reload.Reload(ctx) }

func TestAdoptionRequiresFreshGenerationAtQueriedInstance(t *testing.T) {
	a, target := oxi(t)
	_, other := oxi(t)
	w := p.Value{Type: "A", TTL: 60, Data: "192.0.2.5"}
	res := put(t, a, "blog.example", "blog", &w, nil)
	if res.Status != p.Written {
		t.Fatal(res)
	}
	a.Local = target
	v, err := a.Read(t.Context(), "blog.example")
	if err != nil {
		t.Fatal(err)
	}
	a.Runtime = redirectedReload{target, other}
	err = a.ConfirmAdoption(t.Context(), p.Change{Host: "blog.example", ID: "blog", Want: &w, Before: v})
	if err == nil || other.reloads != 1 || target.gen != v.Revision {
		t.Fatal("unrelated instance reload confirmed ownership", err)
	}
	a.Runtime = target
	v, err = a.Read(t.Context(), "blog.example")
	if err != nil || !v.Pending {
		t.Fatal(v, err)
	}
	if err = a.ConfirmAdoption(t.Context(), p.Change{Host: "blog.example", ID: "blog", Want: &w, Before: v}); err != nil {
		t.Fatal("could not retry the generation-only change on the correct instance", err)
	}
}

func TestAdoptionCannotReloadPendingRecordChanges(t *testing.T) {
	a, target := oxi(t)
	w := p.Value{Type: "A", TTL: 60, Data: "192.0.2.5"}
	if res := put(t, a, "blog.example", "blog", &w, nil); res.Status != p.Written {
		t.Fatal(res)
	}
	target.failure = "busy"
	if res := put(t, a, "other.example", "other", &w, nil); res.Status != p.Written {
		t.Fatal(res)
	}
	v, err := a.Read(t.Context(), "blog.example")
	if err != nil || !v.Pending {
		t.Fatal(v, err)
	}
	reloads := target.reloads
	err = a.ConfirmAdoption(t.Context(), p.Change{Host: "blog.example", ID: "blog", Want: &w, Before: v})
	if err == nil || target.reloads != reloads {
		t.Fatal("adoption loaded unrelated candidate", err)
	}
}
