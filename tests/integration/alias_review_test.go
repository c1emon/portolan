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
