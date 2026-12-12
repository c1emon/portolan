package integration

import (
	"testing"

	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
)

func TestMarkerRetainsLatestCleanupAuthority(t *testing.T) {
	for _, action := range []string{"delete", "update"} {
		t.Run(action, func(t *testing.T) {
			l, dns := markerLab(t)
			independent(l)
			ips := []string{"192.0.2.1"}
			files := p.Snapshot{Format: p.IndependentFormat, Source: "file", Version: 1, Synced: true,
				Ready:    []p.Declaration{{Ref: p.Ref{Object: host, Host: host}}},
				Backends: []p.Backend{{Name: "service", Object: "service", Addresses: ips, Port: 443}}}
			l.accept(files)
			l.run()
			original := dns.records[host][0]
			targets := map[string]plan.Options{"edge": {}}
			if action == "update" {
				ttl := 120
				targets["internal"] = plan.Options{TTL: &ttl}
			}
			l.cfg.Platform.Policies["review"] = plan.Policy{Mode: "manual", Targets: targets}
			l.cfg.Platform.Bindings[1].AllowedPolicies = append(l.cfg.Platform.Bindings[1].AllowedPolicies, "review")
			l.configure()
			files.Version++
			files.Ready[0].Policy = "review"
			l.accept(files)
			_ = l.engine.Plan(l.ctx)
			key := plan.Group("internal", host) + "/A/0"
			if stateOf(t, l).Inventory[key].Refs[0].Policy != "sea-edge" {
				t.Fatal("read-only plan persisted a change of authority")
			}
			l.run()
			step := l.step("internal", "A")
			if step.Mode != "manual" || step.Action != action {
				t.Fatal("expected a manual step", step)
			}
			old := controller.Confirmation(step)
			files.Version++
			files.Ready[0].Backend = "vip"
			l.accept(files)
			l.run()
			stored := stateOf(t, l).Inventory[key]
			if stored.Refs[0].Backend != "service" || stored.Refs[0].Policy != "review" || stored.Confirmed == nil || *stored.Confirmed != original.Value || stored.Proof != original.Proof {
				t.Fatal("unresolved backend superseded authority or changed confirmed ownership")
			}
			l.accept(p.Snapshot{Format: p.IndependentFormat, Source: "sea", Version: 1, Synced: true,
				Backends: []p.Backend{{Name: "vip", Object: "gateway/public", Gateway: "gateway/public", Addresses: ips, Port: 443}}})
			if _, err := l.engine.Run(l.ctx, old); err == nil || dns.writes != 1 {
				t.Fatal("stale authorization after backend switch")
			}
			l.run()
			l.restart()
			files.Version++
			files.Ready = nil
			l.accept(files)
			l.run()
			if dns.writes != 1 || len(dns.records[host]) != 1 || dns.records[host][0] != original {
				t.Fatal("withdrawal fell back to automatic cleanup")
			}
			removal := l.step("internal", "A")
			if removal.Action != "delete" || removal.Mode != "manual" || removal.Refs[0].Policy != "review" || removal.Refs[0].Backend != "vip" {
				t.Fatal("lost latest authorized cleanup reference", removal)
			}
			if _, err := l.engine.Run(l.ctx, controller.Confirmation(removal)); err != nil || len(dns.records[host]) != 0 {
				t.Fatal("fresh manual withdrawal failed", err)
			}
		})
	}
}
