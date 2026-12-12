package integration

import (
	"testing"

	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
)

func TestMarkerApprovalBindsResolvedBackend(t *testing.T) {
	for _, change := range []string{"reference", "default", "owner", "object"} {
		t.Run(change, func(t *testing.T) {
			l, a := markerLab(t)
			independent(l)
			addresses := []string{"192.0.2.1", "192.0.2.2"}
			sea := p.Snapshot{Format: p.IndependentFormat, Source: "sea", Version: 1, Synced: true, Backends: []p.Backend{{Name: "vip", Object: "gateway/public", Gateway: "gateway/public", Addresses: addresses, Port: 443}}}
			l.accept(sea)
			files := p.Snapshot{Format: p.IndependentFormat, Source: "file", Version: 1, Synced: true, Ready: []p.Declaration{{Ref: p.Ref{Object: host, Host: host}}}, Backends: []p.Backend{{Name: "service", Object: "service", Addresses: addresses, Port: 443}}}
			l.accept(files)
			l.run()
			ttlPolicy(l, "manual", 120)
			before := l.step("internal", "A")
			if before.Refs[0].Backend != "service" || before.Refs[0].BackendOwner.Source != "file" || before.RRset == "" {
				t.Fatal("missing default backend evidence", before)
			}
			old := controller.Confirmation(before)
			switch change {
			case "reference":
				files.Version++
				files.Ready[0].Backend = "vip"
				l.accept(files)
			case "default":
				l.cfg.Platform.Bindings[1].DefaultBackend = "vip"
				l.configure()
			case "owner":
				l.cfg.Platform.BackendSources["service"] = plan.BackendSource{Source: "sea"}
				l.configure()
				sea.Version++
				sea.Backends = append(sea.Backends, files.Backends[0])
				l.accept(sea)
			case "object":
				files.Version++
				files.Backends[0].Object = "other-service"
				l.accept(files)
			}
			l.restart()
			now := controller.Confirmation(l.step("internal", "A"))
			if old == now || now == "" {
				t.Fatal("backend change failed to expire approval")
			}
			if _, err := l.engine.Run(l.ctx, old); err == nil || a.writes != 2 {
				t.Fatal("accepted stale group token", err, a.writes)
			}
			if _, err := l.engine.Run(l.ctx, now); err != nil || a.writes != 3 {
				t.Fatal("failed fresh group approval", err, a.writes)
			}
		})
	}
}

// A retiring slot carries its previous references. The confirmation must
// also cover the active backend responsible for shrinking the address set.
func TestMarkerShrinkBindsCurrentBackend(t *testing.T) {
	l, a := markerLab(t)
	independent(l)
	files := p.Snapshot{Format: p.IndependentFormat, Source: "file", Version: 1, Synced: true, Ready: []p.Declaration{{Ref: p.Ref{Object: host, Host: host}}}, Backends: []p.Backend{{Name: "service", Object: "service", Addresses: []string{"192.0.2.1", "192.0.2.2"}, Port: 443}}}
	l.accept(files)
	l.run()
	if a.writes != 2 {
		t.Fatal("fixture did not publish both IPv4 addresses")
	}
	ttlPolicy(l, "manual", 60)
	files.Version++
	files.Backends[0].Addresses = []string{"192.0.2.1"}
	l.accept(files)
	deletion := func() string {
		t.Helper()
		for _, s := range l.engine.Plan(l.ctx).Steps {
			if s.Target == "internal" && s.Action == "delete" {
				return controller.Confirmation(s)
			}
		}
		t.Fatal("missing manual shrink step")
		return ""
	}
	old := deletion()
	l.accept(p.Snapshot{Format: p.IndependentFormat, Source: "sea", Version: 1, Synced: true, Backends: []p.Backend{{Name: "vip", Object: "gateway/public", Gateway: "gateway/public", Addresses: []string{"192.0.2.1"}, Port: 443}}})
	files.Version++
	files.Ready[0].Backend = "vip"
	l.accept(files)
	l.restart()
	if _, err := l.engine.Run(l.ctx, old); err == nil || a.writes != 2 {
		t.Fatal("stale confirmation removed a member after switching backend")
	}
	if _, err := l.engine.Run(l.ctx, deletion()); err != nil || a.writes != 3 || len(a.records[host]) != 1 || a.records[host][0].Data != "192.0.2.1" {
		t.Fatal("fresh shrink approval failed", err)
	}
}
