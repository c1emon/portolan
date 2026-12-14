package integration

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/agent"
	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
)

func TestAliasCycleAfterTypeOrCaseDrift(t *testing.T) {
	for _, addr := range []bool{false, true} {
		l := aliasLab(t)
		remote := childTarget(l, "other", "example.net")
		f := &l.cfg.Platform
		pol := f.Policies["alias"]
		pol.Mode = "manual"
		delete(pol.Targets, "internal")
		f.Policies["alias"] = pol
		f.Policies["other"] = plan.Policy{Mode: "auto", Targets: map[string]plan.Options{"other": {Record: &plan.Record{Mode: "cname", Source: "declaration"}}}}
		f.Bindings[1].AllowedPolicies = append(f.Bindings[1].AllowedPolicies, "other")
		if addr {
			f.Policies["ip"] = plan.Policy{Mode: "manual", Targets: map[string]plan.Options{"public": {Record: &plan.Record{Mode: "address", Source: "backend"}}}}
			f.Bindings[2].AllowedPolicies = append(f.Bindings[2].AllowedPolicies, "ip")
			f.Bindings[2].DefaultBackend = "vip"
		}
		l.configure()
		s := aliasDoc(t, 1, "")
		typ := "CNAME"
		if addr {
			s.Ready[0].CNAME = ""
			s.Ready[0].Policy = "ip"
			typ = "A"
			l.accept(seaAddress(1, "192.0.2.1", 0))
		}
		l.accept(s)
		if _, err := l.engine.Run(l.ctx, controller.Confirmation(l.step("public", typ))); err != nil {
			t.Fatal(err)
		}
		m := &l.targets["public"].records[aliasHost][0]
		m.Type = "CNAME"
		m.Data = "Other.EXAMPLE.net"
		if addr {
			m.Data = "other.example.net"
		}
		rev := service(1)
		rev.Ready = []p.Declaration{{Ref: p.Ref{Object: "reverse", Host: "other.example.net"}, Policy: "other", CNAME: aliasHost}}
		l.accept(rev)
		if l.step("other", "CNAME").Action != "wait" {
			t.Fatal("plan missed cycle", addr)
		}
		l.run()
		if len(remote.records["other.example.net"]) > 0 {
			t.Error("created cycle", addr)
		}
	}
}

type lostDelete struct {
	*target
	missed atomic.Bool
}

func (a *lostDelete) Write(ctx context.Context, c pub.Change) pub.Result {
	if c.Want == nil {
		a.missed.Store(true)
		return pub.Result{Status: pub.Unknown}
	}
	return a.target.Write(ctx, c)
}
func (a *lostDelete) Read(ctx context.Context, h string) (pub.View, error) {
	if a.missed.Swap(false) {
		return pub.View{}, nil
	}
	return a.target.Read(ctx, h)
}
func TestAliasUnknownDeleteEmptyRead(t *testing.T) {
	l := aliasLab(t)
	l.ad["public"] = &lostDelete{target: l.targets["public"]}
	remote := childTarget(l, "other", "example.net")
	f := &l.cfg.Platform
	delete(f.Policies["alias"].Targets, "internal")
	f.Policies["other"] = plan.Policy{Mode: "auto", Targets: map[string]plan.Options{"other": {Record: &plan.Record{Mode: "cname", Source: "declaration"}}}}
	f.Bindings[1].AllowedPolicies = append(f.Bindings[1].AllowedPolicies, "other")
	l.configure()
	s := aliasDoc(t, 1, "")
	s.Ready[0].CNAME = "other.example.net"
	l.accept(s)
	l.run()
	s.Ready = nil
	s.Version++
	l.accept(s)
	l.run()
	if len(stateOf(t, l).Inventory) != 1 {
		t.Fatal("lost deletion reservation")
	}
	l.restart()
	l.ad["public"].(*lostDelete).missed.Store(true)
	l.run()
	if len(stateOf(t, l).Inventory) != 1 {
		t.Fatal("forgot deletion after restart")
	}
	rev := service(1)
	rev.Ready = []p.Declaration{{Ref: p.Ref{Object: "reverse", Host: "other.example.net"}, Policy: "other", CNAME: aliasHost}}
	l.accept(rev)
	l.run()
	if len(remote.records["other.example.net"]) > 0 && len(l.targets["public"].records[aliasHost]) > 0 {
		t.Error("created cycle")
	}
	stale := controller.Confirmation(l.step("public", "CNAME"))
	delete(l.targets["public"].records, aliasHost)
	if _, err := l.engine.Run(l.ctx, stale); err == nil {
		t.Fatal("accepted changed observation")
	}
	confirmAliasDeletion(t, l, "public")
	l.run()
	if len(remote.records["other.example.net"]) != 1 {
		t.Fatal("reverse write did not resume")
	}
}

func TestAliasSharedEntranceBackground(t *testing.T) {
	l := aliasLab(t)
	l.accept(service(1))
	l.accept(seaAddress(1, "192.0.2.1", 0))
	l.accept(aliasDoc(t, 1, inheritFields))
	api := controller.API{Engine: l.engine, Wake: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- api.Reconcile(ctx, 50*time.Millisecond, nil) }()
	defer func() {
		cancel()
		if err := <-done; err != context.Canceled {
			t.Error(err)
		}
	}()
	eventually(t, func() bool {
		st := stateOf(t, l)
		for _, id := range []string{"public", "internal"} {
			if st.Inventory[plan.Group(id, aliasHost)+"/CNAME/0"].Confirmed == nil {
				return false
			}
		}
		return true
	})
}
func TestAliasSharedExitRetainsSNI(t *testing.T) {
	l := aliasLab(t)
	f := &l.cfg.Platform
	b := f.Bindings[1]
	b.Entrance = "second"
	b.Source = "second-file"
	f.Bindings = append(f.Bindings, b)
	b = f.Bindings[2]
	b.Entrance = "second"
	b.Source = "second-nacos"
	f.Bindings = append(f.Bindings, b)
	l.configure()
	l.accept(service(1))
	srv := service(1)
	srv.Source = "second-file"
	l.accept(srv)
	l.accept(seaAddress(1, "192.0.2.1", 0))
	s := aliasDoc(t, 1, inheritFields)
	l.accept(s)
	other := aliasDoc(t, 1, inheritFields)
	other.Source = "second-nacos"
	l.accept(other)
	l.run()
	refs := func() int { return len(stateOf(t, l).Inventory["edge/"+aliasHost+"/SNI/0"].Refs) }
	if refs() != 2 {
		t.Fatal("need shared SNI", refs())
	}
	s = aliasDoc(t, 2, "")
	s.Ready[0].CNAME = "new.example.net"
	l.accept(s)
	if refs() != 1 {
		t.Fatal("expected remaining reference")
	}
	l.ad["internal"].(*markerTarget).occupied = true
	other.Version++
	other.Ready = nil
	l.accept(other)
	l.restart()
	l.run()
	if l.targets["internal"].records[aliasHost][0].Data != host {
		t.Fatal("need failed replacement")
	}
	if len(l.targets["edge"].records[aliasHost]) == 0 {
		t.Error("old SNI deleted despite failed DNS replacement")
	}
	l.ad["internal"].(*markerTarget).occupied = false
	l.restart()
	l.run()
	if len(l.targets["edge"].records[aliasHost]) != 0 {
		t.Fatal("SNI not released after DNS recovery")
	}
}

func TestAliasReturnBackendRetainsSNI(t *testing.T) {
	l := aliasLab(t)
	f := &l.cfg.Platform
	f.Policies["dnsonly"] = plan.Policy{Mode: "auto", Targets: map[string]plan.Options{"public": {Record: &plan.Record{Mode: "cname", Target: "changed.example.net"}}}}
	b := &f.Bindings[2]
	b.DefaultBackend = "vip"
	b.AllowedPolicies = append(b.AllowedPolicies, "dnsonly")
	l.configure()
	l.accept(service(1))
	l.accept(seaAddress(1, "192.0.2.1", 0))
	s := aliasDoc(t, 1, inheritFields)
	l.accept(s)
	l.run()
	l.targets["public"].fail = true
	s.Version++
	s.Ready[0].CNAME = ""
	s.Ready[0].InheritRoute = false
	s.Ready[0].RequireBackend = false
	s.Ready[0].Policy = "dnsonly"
	l.accept(s)
	l.run()
	if len(l.targets["edge"].records[aliasHost]) == 0 {
		t.Error("old SNI deleted despite failed DNS replacement")
	}
	s.Version++
	s.Ready = nil
	l.accept(s)
	l.run()
	if len(l.targets["edge"].records[aliasHost]) != 0 {
		t.Fatal("SNI retained after explicit exit")
	}
}
func TestAliasMultipleRoutes(t *testing.T) {
	l := aliasLab(t)
	a, b := route(), route()
	b.Object = "fxep/second"
	l.accept(snap(1, a, b))
	l.run()
	ss := l.step("public", "CNAME")
	if ss.Action != "none" || len(ss.Refs) != 2 {
		t.Fatalf("service not ready: %s, %d", ss.Action, len(ss.Refs))
	}
	s := aliasDoc(t, 1, "requireBackend: true")
	l.accept(s)
	l.run()
	if len(l.targets["public"].records[aliasHost]) == 0 {
		t.Errorf("identical service references rejected: %v", l.step("public", "CNAME").Reason)
	}
}
func TestAliasMalformedDisk(t *testing.T) {
	l := aliasLab(t)
	l.cfg.Platform.Bindings[1].DefaultBackend = "vip"
	l.configure()
	l.accept(service(1))
	l.accept(seaAddress(1, "192.0.2.1", 0))
	st := stateOf(t, l)
	st.Format = 4
	raw, _ := json.Marshal(st)
	var ser map[string]any
	json.Unmarshal(raw, &ser)
	file := ser["Sources"].(map[string]any)["file"].(map[string]any)
	snapshot := file["Snapshot"].(map[string]any)
	for _, d := range []any{file["Active"].([]any)[0], snapshot["Ready"].([]any)[0]} {
		delete(d.(map[string]any), "Backend")
		d.(map[string]any)["CNAME"] = nil
	}
	if e := l.db.Save("controller", ser); e != nil {
		t.Fatal(e)
	}
	if _, err := controller.Open(l.db); err == nil {
		t.Fatal("controller accepted malformed stored declaration")
	}
	snapshot["Format"] = 4
	if e := l.db.Save("snapshot", snapshot); e != nil {
		t.Fatal(e)
	}
	if _, e := (agent.Reporter{DB: l.db}).State("file"); e == nil {
		t.Error("agent accepted malformed persisted declaration")
	}
}
func TestAliasRetire(t *testing.T) {
	l := aliasLab(t)
	l.accept(aliasDoc(t, 1, ""))
	l.run()
	if len(l.targets["public"].records[aliasHost]) == 0 {
		t.Fatal("no alias to retire")
	}
	f := &l.cfg.Platform
	pol := f.Policies["alias"]
	pol.Retired = true
	pol.Targets = nil
	f.Policies["alias"] = pol
	if e := l.engine.Configure(l.ctx, *f, l.ad); e != nil {
		t.Fatal("cannot retire", e)
	}
	l.run()
	if len(l.targets["public"].records[aliasHost]) > 0 {
		t.Fatal("retirement blocked")
	}
}
func TestAliasRetiredBackendDenied(t *testing.T) {
	l := aliasLab(t)
	f := &l.cfg.Platform
	pol := f.Policies["alias"]
	pol.Retired = true
	pol.Targets = nil
	f.Policies["alias"] = pol
	l.configure()
	l.accept(service(1))
	l.accept(seaAddress(1, "192.0.2.1", 0))
	l.run()
	if len(l.targets["public"].records[host]) == 0 {
		t.Fatal("no original")
	}
	s := service(2)
	s.Ready[0].Backend = "forbidden"
	s.Ready[0].Policy = "alias"
	l.accept(s)
	l.run()
	if len(l.targets["public"].records[host]) == 0 {
		t.Fatal("forbidden backend repointed to retired policy deleted original service")
	}
}
func TestAliasTransferRetainsSNI(t *testing.T) {
	l := aliasLab(t)
	f := &l.cfg.Platform
	f.Policies["dnsonly"] = plan.Policy{Mode: "auto", Targets: map[string]plan.Options{"public": {Record: &plan.Record{Mode: "cname", Target: "changed.example.net"}}}}
	b := f.Bindings[1]
	b.Source = "new"
	b.AllowedPolicies = append(b.AllowedPolicies, "dnsonly")
	f.Bindings = append(f.Bindings, b)
	l.configure()
	l.accept(service(1))
	l.accept(seaAddress(1, "192.0.2.1", 0))
	s := aliasDoc(t, 1, inheritFields)
	l.accept(s)
	l.run()
	l.targets["public"].fail = true
	s.Source = "new"
	s.Ready[0].CNAME = ""
	s.Ready[0].InheritRoute = false
	s.Ready[0].RequireBackend = false
	s.Ready[0].Policy = "dnsonly"
	s.Ready[0].Backend = "vip"
	l.accept(s)
	if err := l.engine.Transfer(l.ctx, "edge/"+aliasHost, "nacos", "new"); err != nil {
		t.Fatal(err)
	}
	l.restart()
	l.run()
	if l.targets["public"].records[aliasHost][0].Data != host {
		t.Fatal("expected unchanged DNS")
	}
	if len(l.targets["edge"].records[aliasHost]) == 0 {
		t.Error("old SNI deleted despite failed DNS replacement")
	}
}

func confirmAliasDeletion(t *testing.T, l *lab, id string) {
	t.Helper()
	s := l.step(id, "CNAME")
	if s.Action != "confirm-delete" || s.Mode != "manual" {
		t.Fatal(s.Action, s.Reason)
	}
	token := controller.Confirmation(s)
	before := l.targets[id].writes
	if err := l.engine.ResolveUnowned(l.ctx, token); err == nil {
		t.Fatal("used first-create resolution for deletion")
	}
	if _, err := l.engine.Run(l.ctx, token); err != nil {
		t.Fatal(err)
	}
	if _, err := l.engine.Run(l.ctx, token); err == nil {
		t.Fatal("confirmation replay")
	}
	if l.targets[id].writes != before {
		t.Fatal("settlement mutated DNS")
	}
}
func TestAliasDeleteStillPresent(t *testing.T) {
	l := aliasLab(t)
	a := l.ad["internal"].(*markerTarget)
	delete(l.cfg.Platform.Policies["alias"].Targets, "public")
	l.configure()
	s := aliasDoc(t, 1, "")
	l.accept(s)
	l.run()
	a.drop = true
	s.Ready = nil
	s.Version++
	l.accept(s)
	l.run()
	l.restart()
	confirmAliasDeletion(t, l, "internal")
	if len(a.records[aliasHost]) != 1 {
		t.Fatal("lost original member")
	}
	a.drop = false
	l.run()
	if len(a.records[aliasHost]) != 0 {
		t.Fatal("retry did not finish")
	}
}

func TestAliasReassertBeforeDeleteConfirmation(t *testing.T) {
	for _, id := range []string{"public", "internal"} {
		l := aliasLab(t)
		if id == "public" {
			l.ad[id] = &lostDelete{target: l.targets[id]}
			delete(l.cfg.Platform.Policies["alias"].Targets, "internal")
		} else {
			delete(l.cfg.Platform.Policies["alias"].Targets, "public")
		}
		l.configure()
		s := aliasDoc(t, 1, "")
		l.accept(s)
		l.run()
		if id == "internal" {
			l.ad[id].(*markerTarget).drop = true
		}
		s.Ready = nil
		s.Version++
		l.accept(s)
		l.run()
		delete(l.targets[id].records, aliasHost)
		l.restart()
		old := controller.Confirmation(l.step(id, "CNAME"))
		l.accept(aliasDoc(t, 3, ""))
		l.run()
		if _, err := l.engine.Run(l.ctx, old); err == nil {
			t.Fatal("old confirmation survived reassertion")
		}
		confirmAliasDeletion(t, l, id)
		if id == "internal" {
			l.ad[id].(*markerTarget).drop = false
		}
		l.run()
		if len(l.targets[id].records[aliasHost]) != 1 {
			t.Fatal("did not republish", id)
		}
	}
}
