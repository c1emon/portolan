package integration

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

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
