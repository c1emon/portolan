package integration

import (
	"testing"

	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
)

func childTarget(l *lab, id, zone string) *target {
	t := &target{scope: id, types: []string{"CNAME", "A", "AAAA"}, records: map[string][]pub.Member{}}
	l.ad[id] = t
	l.cfg.Platform.Targets[id] = plan.Target{Type: "cloudflare", Zone: zone}
	return t
}
func TestAliasCrossZoneDrift(t *testing.T) {
	l := aliasLab(t)
	remote := childTarget(l, "other", "example.net")
	f := &l.cfg.Platform
	pol := f.Policies["alias"]
	pol.Mode = "manual"
	delete(pol.Targets, "internal")
	f.Policies["alias"] = pol
	f.Policies["other"] = plan.Policy{Mode: "auto", Targets: map[string]plan.Options{"other": {Record: &plan.Record{Mode: "cname", Source: "declaration"}}}}
	f.Bindings[1].AllowedPolicies = append(f.Bindings[1].AllowedPolicies, "other")
	l.configure()
	s := aliasDoc(t, 1, "")
	l.accept(s)
	if _, err := l.engine.Run(l.ctx, controller.Confirmation(l.step("public", "CNAME"))); err != nil {
		t.Fatal(err)
	}
	l.targets["public"].records[aliasHost][0].Data = "other.example.net"
	rev := service(1)
	rev.Ready = []p.Declaration{{Ref: p.Ref{Object: "reverse", Host: "other.example.net"}, Policy: "other", CNAME: aliasHost}}
	l.accept(rev)
	if l.step("other", "CNAME").Action != "wait" {
		t.Fatal("plan missed drift")
	}
	l.run()
	if len(remote.records["other.example.net"]) > 0 {
		t.Error("created cross-zone cycle")
	}
	l.targets["public"].records[aliasHost][0].Data = host
	l.run()
	if len(remote.records["other.example.net"]) != 1 {
		t.Fatal("did not recover after drift cleared")
	}
}
func TestAliasEntranceMigration(t *testing.T) {
	l := aliasLab(t)
	l.accept(service(1))
	l.accept(seaAddress(1, "192.0.2.1", 0))
	l.accept(aliasDoc(t, 1, inheritFields))
	l.run()
	f := &l.cfg.Platform
	f.Targets["other"] = plan.Target{Type: "caddy", Port: 443}
	l.ad["other"] = &target{scope: "other", types: []string{"SNI"}, records: map[string][]pub.Member{}}
	pol := f.Policies["inherit"]
	delete(pol.Targets, "edge")
	pol.Targets["other"] = plan.Options{}
	for _, id := range []string{"public", "internal"} {
		o := pol.Targets[id]
		o.DependsOn = "other"
		pol.Targets[id] = o
	}
	l.configure()
	l.run()
	if len(l.targets["edge"].records[aliasHost]) == 0 {
		t.Error("removed live SNI while new instance lacks service")
	}
	l.restart()
	l.run()
	if len(l.targets["edge"].records[aliasHost]) != 1 {
		t.Fatal("lost old SNI on restart")
	}
	l.policy(func(p *plan.Policy) { p.Targets["other"] = plan.Options{} })
	l.run()
	l.run()
	if len(l.targets["edge"].records[aliasHost]) != 0 || len(l.ad["other"].(*target).records[aliasHost]) != 1 {
		t.Fatal("failed to finish SNI migration")
	}
	if l.targets["public"].writes != 2 {
		t.Fatal("rewrote DNS")
	}
}
func TestAliasDelegatedOwner(t *testing.T) {
	l := aliasLab(t)
	childTarget(l, "child", "sub.example.com")
	l.configure()
	l.accept(service(1))
	l.accept(seaAddress(1, "192.0.2.1", 0))
	l.run()
	s := aliasDoc(t, 1, "requireBackend: true")
	s.Ready[0].Host = "alias.sub.example.com"
	s.Ready[0].Object = s.Ready[0].Host
	l.accept(s)
	l.run()
	if len(l.targets["public"].records[s.Ready[0].Host]) > 0 {
		t.Error("wrote alias through parent despite more specific zone")
	}
	if len(l.targets["internal"].records[s.Ready[0].Host]) != 1 {
		t.Fatal("independent view blocked")
	}
}
func TestAliasDelegationInvalidatesApproval(t *testing.T) {
	l := aliasLab(t)
	f := &l.cfg.Platform
	pol := f.Policies["alias"]
	pol.Mode = "manual"
	f.Policies["alias"] = pol
	l.configure()
	svc := service(1)
	svc.Ready[0].Host = "blog.sub.example.com"
	svc.Ready[0].Object = svc.Ready[0].Host
	l.accept(svc)
	l.accept(seaAddress(1, "192.0.2.1", 0))
	l.run()
	s := aliasDoc(t, 1, "requireBackend: true")
	s.Ready[0].CNAME = svc.Ready[0].Host
	l.accept(s)
	token := controller.Confirmation(l.step("public", "CNAME"))
	childTarget(l, "unrelated", "elsewhere.example.org")
	l.configure()
	if controller.Confirmation(l.step("public", "CNAME")) != token {
		t.Fatal("unrelated authority revoked approval")
	}
	childTarget(l, "child", "sub.example.com")
	l.configure()
	if l.step("public", "CNAME").Action != "wait" {
		t.Fatal("expected child wait")
	}
	delete(f.Targets, "child")
	delete(l.ad, "child")
	l.configure()
	l.restart()
	if _, err := l.engine.Run(l.ctx, token); err == nil {
		t.Error("stale approval executed after disappearing authority")
	}
}
