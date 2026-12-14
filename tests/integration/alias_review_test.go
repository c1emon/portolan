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
