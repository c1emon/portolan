package integration

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	"github.com/c1emon/portolan/internal/store"
)

func independent(l *lab) {
	f := &l.cfg.Platform
	f.BackendSources = map[string]plan.BackendSource{"vip": {Source: "sea", Gateway: "gateway/public"}, "service": {Source: "file"}}
	sea := &f.Bindings[0]
	sea.Entrance = "edge"
	sea.DefaultBackend, sea.AllowedBackends = "vip", []string{"vip"}
	f.Bindings = append(f.Bindings, plan.Binding{Source: "file", Entrance: "edge", DefaultBackend: "service", AllowedBackends: []string{"vip", "service"}, DefaultPolicy: "sea-edge", AllowedPolicies: []string{"sea-edge"}})
	l.configure()
}

func stateOf(t *testing.T, l *lab) controller.State {
	t.Helper()
	var s controller.State
	if err := l.db.Load("controller", &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestBackendAuthorizationAndDependencyRecovery(t *testing.T) {
	l := setup(t)
	independent(l)
	sea := p.Snapshot{Format: p.IndependentFormat, Source: "sea", Version: 1, Synced: true, Backends: []p.Backend{{Name: "vip", Object: "gateway/public", Gateway: "gateway/public", Addresses: []string{"2001:db8::1"}, Port: 8443}}}
	l.accept(sea)
	files := p.Snapshot{Format: p.IndependentFormat, Source: "file", Version: 1, Synced: true, Ready: []p.Declaration{{Ref: p.Ref{Object: host, Host: host}, Backend: "vip"}, {Ref: p.Ref{Object: "other.example.com", Host: "other.example.com"}}}, Backends: []p.Backend{{Name: "vip", Object: "vip", Addresses: []string{"192.0.2.99"}}, {Name: "service", Object: "service", Addresses: []string{"192.0.2.2"}}}}
	l.accept(files)
	r := l.run()
	if !strings.Contains(strings.Join(r.Issues, " "), "backend definition not authorized") || l.targets["edge"].records[host][0].Data != "[2001:db8::1]:8443" || l.targets["internal"].records[host][0].Data != "2001:db8::1" {
		t.Fatal("authorization or backend port", r)
	}
	sea.Version++
	sea.Backends[0].Object = "gateway/other"
	l.accept(sea)
	if r := l.run(); !strings.Contains(strings.Join(r.Issues, " "), "sea backend vip: backend definition not authorized") || len(l.targets["edge"].records[host]) != 1 {
		t.Fatal("inconsistent Gateway provenance", r)
	}
	// Two independent failures must not withdraw either previously accepted item.
	files.Version++
	files.Ready[0].Backend = "forbidden"
	files.Backends[1].Addresses = []string{"invalid"}
	l.accept(files)
	l.restart()
	r = l.run()
	if len(r.Issues) < 3 || l.targets["edge"].records["other.example.com"][0].Data != "192.0.2.2:443" || len(l.targets["edge"].records[host]) != 1 {
		t.Fatal("lost last accepted records", r)
	}
	if err := l.engine.Accept("file", p.Snapshot{Source: "file", Version: 3, Synced: true}); err == nil {
		t.Fatal("accepted format downgrade")
	}
	if err := l.engine.Accept("file", p.Snapshot{Format: p.IndependentFormat, Source: "file", Version: 1, Synced: true}); err == nil {
		t.Fatal("accepted stale envelope")
	}
	sea.Version++
	sea.Backends = nil
	l.accept(sea)
	files.Version++
	files.Ready = files.Ready[:1]
	files.Ready[0].Backend = "vip"
	files.Backends = nil
	l.accept(files)
	r = l.run()
	if !strings.Contains(strings.Join(r.Issues, " "), "vip awaiting") || len(l.targets["edge"].records[host]) != 1 || len(l.targets["edge"].records["other.example.com"]) != 0 {
		t.Fatal("dependency blocked independent withdrawal", r)
	}
	sea.Version++
	sea.Backends = []p.Backend{{Name: "vip", Object: "gateway/public", Gateway: "gateway/public", Reason: "VIP pending"}}
	l.accept(sea)
	r = l.run()
	if !strings.Contains(strings.Join(r.Issues, " "), "VIP pending") || len(l.targets["edge"].records[host]) != 1 {
		t.Fatal(r)
	}
	sea.Version++
	sea.Backends[0].Reason = ""
	sea.Backends[0].Addresses = []string{"192.0.2.80"}
	l.accept(sea)
	l.run()
	if got := l.targets["edge"].records[host][0].Data; got != "192.0.2.80:443" {
		t.Fatal(got)
	}
}

func TestLegacyEntranceMigrationAtomicAndRestart(t *testing.T) {
	l := setup(t)
	d := route()
	l.accept(snap(1, d))
	l.run()
	original := stateOf(t, l)
	old := plan.Logical(plan.Claim{Source: "sea", Declaration: d})
	entry := (plan.Reference{EntranceID: "edge"}).Entrance(host)
	delete(original.Owners, entry)
	original.Owners[old], original.PreviousOwners[old] = "sea", "original-owner"
	var pendingKey string
	for k, item := range original.Inventory {
		item.Refs[0].EntranceID = ""
		original.Inventory[k] = item
	}
	for k, item := range original.Inventory {
		pendingKey = k
		item.Action = "update"
		original.Inventory[k] = item
		original.Migrations["interrupted"] = []plan.Item{item}
		break
	}
	if err := l.db.Save("controller", original); err != nil {
		t.Fatal(err)
	}
	l.db.Close()
	var err error
	l.db, err = store.Open(l.dbpath)
	if err != nil {
		t.Fatal(err)
	}
	l.engine, err = controller.Open(l.db)
	if err != nil {
		t.Fatal(err)
	}
	writes := l.targets["edge"].writes
	l.cfg.Platform.Bindings[0].Entrance = "edge"
	b := l.cfg.Platform.Bindings[0]
	b.Entrance = "other"
	b.Source = "different"
	l.cfg.Platform.Bindings = append(l.cfg.Platform.Bindings, b)
	if err := l.engine.Configure(l.ctx, l.cfg.Platform, l.ad); err == nil {
		t.Fatal("accepted ambiguous legacy mapping")
	}
	if got := stateOf(t, l); !reflect.DeepEqual(got, original) {
		t.Fatal("partial migration persisted")
	}
	l.cfg.Platform.Bindings = slices.Delete(l.cfg.Platform.Bindings, 1, 2)
	l.configure()
	l.restart()
	got := stateOf(t, l)
	if got.Owners[entry] != "sea" || got.PreviousOwners[entry] != "original-owner" || got.Owners[old] != "" || got.PreviousOwners[old] != "" || got.Inventory[pendingKey].Action != "update" || got.Migrations["interrupted"][0].Refs[0].EntranceID != "edge" {
		t.Fatal("ownership or pending write migration", got)
	}
	for _, item := range got.Inventory {
		if item.Refs[0].EntranceID != "edge" {
			t.Fatal(item)
		}
	}
	l.run()
	if l.targets["edge"].writes != writes {
		t.Fatal("identifier migration caused target write")
	}
}

func TestTransferRejectsSupersededDestinationDeclaration(t *testing.T) {
	l := setup(t)
	independent(l)
	l.accept(snap(1, route()))
	l.run()
	f := p.Snapshot{Source: "file", Version: 1, Synced: true, Format: p.IndependentFormat,
		Backends: []p.Backend{{Name: "service", Object: "service", Addresses: []string{"192.0.2.5"}}},
		Ready:    []p.Declaration{{Ref: p.Ref{Object: host, Host: host}}}}
	l.accept(f)
	f.Version++
	f.Ready[0].Backend = "forbidden"
	l.accept(f)
	entry := (plan.Reference{EntranceID: "edge"}).Entrance(host)
	if err := l.engine.Transfer(l.ctx, entry, "sea", "file"); err == nil {
		t.Fatal("transferred to an older declaration after its replacement was rejected")
	}
}

func TestEntranceIdentitySurvivesWithdrawalAndRestart(t *testing.T) {
	l := setup(t)
	independent(l)
	d := route()
	l.accept(snap(1, d))
	l.run()
	f := p.Snapshot{Source: "file", Version: 1, Synced: true, Format: p.IndependentFormat,
		Backends: []p.Backend{{Name: "service", Object: "service", Addresses: []string{"192.0.2.5"}}},
		Ready:    []p.Declaration{{Ref: p.Ref{Object: host, Host: host}}}}
	l.accept(f)
	entry := (plan.Reference{EntranceID: "edge"}).Entrance(host)
	if err := l.engine.Transfer(l.ctx, entry, "sea", "file"); err != nil {
		t.Fatal(err)
	}
	f.Version++
	f.Ready = nil
	l.accept(f)
	l.run()
	l.restart()
	if got := stateOf(t, l); got.Owners[entry] != "file" || len(got.Inventory) > 0 {
		t.Fatal("test requires a retained transfer with no inventory")
	}
	third := l.cfg.Platform.Bindings[1]
	third.Source = "third"
	l.cfg.Platform.Bindings = append(l.cfg.Platform.Bindings, third)
	l.configure()
	l.cfg.Platform.Bindings[2].Entrance = "another"
	l.configure() // The unrelated source has no evidence under this entrance.
	seaBinding := l.cfg.Platform.Bindings[0]
	l.cfg.Platform.Bindings = slices.Clone(l.cfg.Platform.Bindings[1:])
	l.configure() // Removing a former source entirely revokes its rights.
	l.restart()
	l.cfg.Platform.Bindings = append([]plan.Binding{seaBinding}, l.cfg.Platform.Bindings...)
	for _, id := range []string{"another", ""} {
		l.cfg.Platform.Bindings[0].Entrance = id
		if err := l.engine.Configure(l.ctx, l.cfg.Platform, l.ad); err == nil {
			t.Fatal("previous owner detached from transferred entrance")
		}
	}
	l.cfg.Platform.Bindings[0].Entrance = "edge"
	l.configure()
	if r := l.run(); len(r.Steps) > 0 || !strings.Contains(strings.Join(r.Issues, " "), "ignored after transfer") {
		t.Fatal(r)
	}
}

func TestPendingBackendReportedWithoutConsumers(t *testing.T) {
	l := setup(t)
	independent(l)
	l.accept(p.Snapshot{Source: "sea", Version: 1, Synced: true, Format: p.IndependentFormat, Backends: []p.Backend{
		{Name: "vip", Gateway: "gateway/public", Object: "gateway/public", Reason: "VIP pending"},
	}})
	if r := l.run(); len(r.Steps) != 0 || !strings.Contains(strings.Join(r.Issues, " "), "sea backend vip: VIP pending") {
		t.Fatal(r)
	}
}

func TestExplicitEmptyBackendReplayAfterRestart(t *testing.T) {
	l := setup(t)
	independent(l)
	s := p.Snapshot{Source: "sea", Version: 1, Synced: true, Format: p.IndependentFormat, Backends: []p.Backend{}}
	l.accept(s)
	l.restart()
	l.accept(s)
}

func TestRevokedBackendGrantDoesNotCompeteWithAuthorizedSource(t *testing.T) {
	l := setup(t)
	independent(l)
	l.accept(p.Snapshot{Source: "file", Format: p.IndependentFormat, Version: 1, Synced: true, Ready: []p.Declaration{{Ref: p.Ref{Object: host, Host: host}, Backend: "vip"}}})
	// Revoke this reference before the File source ever acquires inventory.
	l.cfg.Platform.Bindings[1].AllowedBackends = []string{"service"}
	l.configure()
	l.accept(snap(1, route()))
	r := l.run()
	if !strings.Contains(strings.Join(r.Issues, " "), "backend not authorized") || len(l.targets["edge"].records[host]) != 1 {
		t.Fatalf("revoked reference blocked Sea: %+v", r)
	}
}

func TestUnresolvablePolicyDoesNotBlockAnotherSource(t *testing.T) {
	l := setup(t)
	independent(l)
	f := &l.cfg.Platform
	f.Policies["bad-alias"] = plan.Policy{Mode: "auto", Targets: map[string]plan.Options{"public": {Record: &plan.Record{Mode: "cname", Target: host}}}}
	f.Bindings[1].DefaultPolicy = "bad-alias"
	f.Bindings[1].AllowedPolicies = []string{"bad-alias"}
	l.configure()
	l.accept(p.Snapshot{Source: "file", Format: p.IndependentFormat, Version: 1, Synced: true,
		Backends: []p.Backend{{Name: "service", Object: "service", Addresses: []string{"192.0.2.2"}}},
		Ready:    []p.Declaration{{Ref: p.Ref{Object: host, Host: host}}}})
	l.accept(snap(1, route()))
	r := l.run()
	if !strings.Contains(strings.Join(r.Issues, " "), "CNAME points to itself") || len(l.targets["edge"].records[host]) != 1 {
		t.Fatalf("invalid destination blocked Sea: %+v", r)
	}
}
