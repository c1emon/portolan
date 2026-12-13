package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
)

func TestDomainReloadKeepsIdentity(t *testing.T) {
	l := setup(t)
	api := &controller.API{Engine: l.engine}
	l.cfg.Platform.Bindings[0].AllowedDomains = []string{}
	setTokens(l, api, map[string]string{"original": "sea"})
	l.cfg.Platform.Bindings[0].AllowedDomains = []string{"*"}
	if _, err := api.Configure(l.ctx, l.cfg.Platform, l.ad, map[string]string{"candidate": "sea"}, false); err == nil {
		t.Fatal("invalid reload")
	}
	body, _ := json.Marshal(snap(1, route()))
	for token, want := range map[string]int{"original": 204, "candidate": 401} {
		req := httptest.NewRequest("POST", "/snapshot", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		api.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("status %d, want %d", w.Code, want)
		}
	}
	if len(stateOf(t, l).Sources["sea"].Active) != 0 {
		t.Fatal("lost original restriction")
	}
}

func (l *lab) domains(index int, rules ...string) {
	l.t.Helper()
	l.cfg.Platform.Bindings[index].AllowedDomains = rules
	l.configure()
}

func TestDomainMixedSnapshots(t *testing.T) {
	l := setup(t)
	independent(l)
	l.domains(0, host)
	const fileHost = "files.example.com"
	l.domains(1, fileHost)
	d := route()
	bad := d
	bad.Host = fileHost
	l.accept(snap(1, d, bad))
	files := p.Snapshot{Format: p.IndependentFormat, Source: "file", Version: 1, Synced: true,
		Ready:    []p.Declaration{{Ref: p.Ref{Host: fileHost, Object: "files"}}, {Ref: p.Ref{Host: host, Object: "blog"}}},
		Backends: []p.Backend{{Name: "service", Object: "service", Addresses: []string{"192.0.2.10"}}}}
	l.accept(files)
	issues := strings.Join(l.run().Issues, " ")
	if !strings.Contains(issues, "sea "+d.Object+" "+fileHost+": domain not authorized") || !strings.Contains(issues, "file blog "+host+": domain not authorized") {
		t.Fatal(issues)
	}
	edge := l.targets["edge"]
	if len(edge.records[host]) != 1 || edge.records[fileHost][0].Data != "192.0.2.10:443" {
		t.Fatal("mixed snapshot blocked")
	}
	l.domains(1, []string{}...)
	files.Version++
	files.Backends[0].Addresses = []string{"192.0.2.11"}
	l.accept(files)
	d.Addresses = []string{"192.0.2.42"}
	l.accept(snap(2, d))
	l.run()
	if edge.records[host][0].Data != "192.0.2.42:443" || edge.records[fileHost][0].Data != "192.0.2.10:443" || stateOf(t, l).Sources["file"].Backends["service"].Addresses[0] != "192.0.2.11" {
		t.Fatal("backend or ownership isolation")
	}
	l.domains(1, fileHost)
	l.run()
	if edge.records[fileHost][0].Data != "192.0.2.11:443" {
		t.Fatal("backend not refreshed")
	}
}

func TestDomainTransferReplay(t *testing.T) {
	l := setup(t)
	d := route()
	l.bind("other", d.Gateway, "sea-edge")
	l.domains(1, "other.example.com")
	sea := snap(1, d)
	l.accept(sea)
	l.run()
	o := snap(1, d)
	o.Source = "other"
	l.accept(o)
	entry := "edge/" + host
	transfer := func() error { return l.engine.Transfer(l.ctx, entry, "sea", "other") }
	l.domains(1, host)
	l.restart()
	if !stateOf(t, l).Sources["other"].AwaitingReplay || transfer() == nil || l.step("edge", "SNI").Action != "none" {
		t.Fatal("unreported claim acquired rights")
	}
	l.accept(o)
	if l.step("edge", "SNI").Action != "conflict" {
		t.Fatal("replay did not activate claimant")
	}
	l.domains(1, "other.example.com")
	if transfer() == nil || stateOf(t, l).Owners[entry] != "sea" {
		t.Fatal("revoked transfer")
	}
	l.domains(1, host)
	l.domains(0, "other.example.com")
	// A refused replacement forces the old owner through accepted() on replay.
	d.Backend = "sea-gateway"
	sea = snap(2, d)
	l.accept(sea)
	if err := transfer(); err != nil {
		t.Fatal(err)
	}
	l.domains(0, host)
	if !stateOf(t, l).Sources["sea"].AwaitingReplay {
		t.Fatal("old owner is not awaiting replay")
	}
	l.accept(sea)
	l.restart()
	l.run()
	state := stateOf(t, l)
	src := state.Sources["sea"]
	if src.AwaitingReplay || len(src.Active) != 1 || src.Active[0].Backend != d.Backend {
		t.Fatal("old owner's replacement was not reauthorized")
	}
	if state.Owners[entry] != "other" || l.step("edge", "SNI").Action != "none" {
		t.Fatal("replay undid transfer")
	}
}

func TestDomainFrozenRetirement(t *testing.T) {
	l := setup(t)
	l.policy(edgeOnly)
	d := route()
	l.accept(snap(1, d))
	l.run()
	// A second authorized claim holds the entrance without an inventory
	// reference while its backend has never been observed.
	b := &l.cfg.Platform.Bindings[0]
	l.cfg.Platform.BackendSources["pending"] = plan.BackendSource{Source: "file"}
	b.AllowedBackends = append(b.AllowedBackends, "pending")
	l.configure()
	sibling := d
	sibling.Object, sibling.Backend = "fxep/second", "pending"
	l.accept(snap(2, d, sibling))
	l.domains(0, "other.example.com")
	// Changing the default while frozen must not replace cleanup authority.
	l.cfg.Platform.Policies["new"] = plan.Policy{Mode: "auto", Targets: map[string]plan.Options{"edge": {}}}
	b.DefaultPolicy = "new"
	b.AllowedPolicies = append(b.AllowedPolicies, "new")
	l.policy(func(p *plan.Policy) { *p = plan.Policy{Mode: "manual", Retired: true} })
	l.restart()
	l.run()
	entry := "edge/" + host
	step := l.step("edge", "SNI")
	if step.Action != "delete" || step.Mode != "manual" || stateOf(t, l).Owners[entry] != "sea" {
		t.Fatal("retirement lost pending cleanup or ownership")
	}
	if _, err := l.engine.Run(l.ctx, controller.Confirmation(step)); err != nil {
		t.Fatal(err)
	}
	l.restart()
	state := stateOf(t, l)
	if len(state.Inventory) != 0 || state.Owners[entry] != "" {
		t.Fatal("retired owner retained after verified cleanup")
	}
	l.bind("other", d.Gateway, "new")
	o := snap(1, d)
	o.Source = "other"
	l.accept(o)
	if l.step("edge", "SNI").Action != "create" {
		t.Fatal("retired owner blocked authorized successor")
	}
}

func TestDomainFrozenDiagnostics(t *testing.T) {
	l := setup(t)
	l.policy(edgeOnly)
	l.accept(snap(1, route()))
	l.run()
	l.domains(0, "other.example.com")
	api := &controller.API{Engine: l.engine}
	setTokens(l, api, map[string]string{"admin-secret": "@admin"})
	r := l.run()
	if len(r.Issues) != 1 || !strings.Contains(r.Issues[0], host+": domain not authorized") {
		t.Errorf("expected a single domain denial, got %v", r.Issues)
	}
	found := false
	for _, row := range *queryStatus(t, api, "/failures", "admin-secret", 200).Failures {
		if strings.Contains(row.Reason, "backend") {
			t.Error("domain denial reported as a backend problem")
		}
		if row.Owner == "sea" && row.Object == host && row.Reason == "domain not authorized" && row.Backend == "" {
			found = true
		}
	}
	if !found {
		t.Fatal("missing domain diagnosis")
	}
}

func TestDomainAdoption(t *testing.T) {
	l := setup(t)
	l.accept(snap(1, route()))
	edge := l.targets["edge"]
	edge.records[host] = []pub.Member{{ID: "existing", Value: *l.step("edge", "SNI").Want}}
	step := l.step("edge", "SNI")
	if step.Action != "adopt" {
		t.Fatal(step.Action)
	}
	old := controller.Confirmation(step)
	l.domains(0, "else.example.com")
	if l.engine.Adopt(l.ctx, old) == nil {
		t.Fatal("revoked adoption")
	}
	l.domains(0, host)
	if l.engine.Adopt(l.ctx, old) == nil || len(stateOf(t, l).Inventory) != 0 {
		t.Fatal("stale adoption")
	}
	if err := l.engine.Adopt(l.ctx, controller.Confirmation(l.step("edge", "SNI"))); err != nil {
		t.Fatal(err)
	}
}

func TestDomainReplacement(t *testing.T) {
	for _, kind := range []string{"policy", "backend", "waiting", "exit"} {
		t.Run(kind, func(t *testing.T) {
			l := setup(t)
			independent(l)
			l.policy(edgeOnly)
			f := &l.cfg.Platform
			f.Policies["alt"] = plan.Policy{Mode: "manual", Targets: map[string]plan.Options{"edge": {}}}
			b := &f.Bindings[0]
			b.AllowedPolicies = append(b.AllowedPolicies, "alt")
			b.AllowedBackends = append(b.AllowedBackends, "service")
			l.configure()
			l.accept(p.Snapshot{Format: p.IndependentFormat, Source: "file", Synced: true, Version: 1, Backends: []p.Backend{{Name: "service", Object: "service", Addresses: []string{"192.0.2.12"}}}})
			d := route()
			l.accept(snap(1, d))
			l.run()
			l.domains(0, "else.example.com")
			if kind == "policy" {
				d.Policy = "alt"
			} else {
				d.Backend = "service"
			}
			replacement := snap(2, d)
			l.accept(replacement)
			l.restart()
			l.domains(0, host)
			l.configure()
			l.restart()
			r := l.run()
			src := stateOf(t, l).Sources["sea"]
			if !src.AwaitingReplay || !strings.Contains(strings.Join(r.Issues, " "), "awaiting authorized snapshot replay") || len(src.Active) != 1 || src.Active[0].Backend != "" || src.Active[0].Policy != "" || l.targets["edge"].writes != 1 {
				t.Fatal("promoted rejected replacement")
			}
			if kind == "waiting" || kind == "exit" {
				next := snap(3)
				if kind == "waiting" {
					next.Waiting = []p.Pending{{Ref: d.Ref, Reason: "pending"}}
					l.accept(next)
					l.restart()
					l.run()
					if l.targets["edge"].writes != 1 || len(stateOf(t, l).Sources["sea"].Active) != 1 {
						t.Fatal("waiting lost association")
					}
				}
				l.accept(snap(4))
				l.restart()
				l.run()
				replacement.Backends[0].Name = "vip"
				if l.engine.Accept("sea", replacement) == nil || len(stateOf(t, l).Sources["sea"].Active) != 0 || len(l.targets["edge"].records[host]) != 0 {
					t.Fatal("withdrawn association revived")
				}
				return
			}
			l.accept(replacement)
			l.run()
			src = stateOf(t, l).Sources["sea"]
			if src.AwaitingReplay || src.Active[0].Policy != d.Policy || src.Active[0].Backend != d.Backend {
				t.Fatal("replay ignored")
			}
			if kind == "backend" && l.targets["edge"].records[host][0].Data != "192.0.2.12:443" {
				t.Fatal("new backend missing")
			}
		})
	}
}

func TestDomainRename(t *testing.T) {
	l := setup(t)
	l.domains(0, host)
	d := route()
	l.accept(snap(1, d))
	l.run()
	renamed := d
	renamed.Host = "new.example.com"
	l.accept(snap(2, d, renamed))
	l.run()
	edge := l.targets["edge"]
	if len(edge.records[host]) != 1 || len(edge.records[renamed.Host]) != 0 {
		t.Fatal("parallel rename")
	}
	l.accept(snap(3, renamed))
	l.run()
	if len(edge.records[host])+len(edge.records[renamed.Host]) != 0 {
		t.Fatal("direct rename")
	}
}

func TestDomainFrozenCleanup(t *testing.T) {
	l := setup(t)
	l.policy(edgeOnly)
	d := route()
	l.accept(snap(1, d))
	l.run()
	l.cfg.Platform.Policies["review"] = plan.Policy{Mode: "manual", Targets: map[string]plan.Options{"edge": {}}}
	b := &l.cfg.Platform.Bindings[0]
	b.DefaultPolicy = "review"
	b.AllowedPolicies = append(b.AllowedPolicies, "review")
	l.configure()
	d.Addresses = []string{"192.0.2.31"}
	l.accept(snap(2, d))
	old := controller.Confirmation(l.step("edge", "SNI"))
	l.domains(0, host, "another.example.com")
	if controller.Confirmation(l.step("edge", "SNI")) != old {
		t.Fatal("unrelated rule revoked confirmation")
	}
	l.domains(0, "another.example.com")
	d.Addresses = []string{"192.0.2.32"}
	l.accept(snap(3, d))
	l.restart()
	l.run()
	edge := l.targets["edge"]
	frozen := l.step("edge", "SNI")
	if edge.writes != 1 || frozen.Action != "conflict" || !strings.Contains(frozen.Reason, "domain not authorized") || stateOf(t, l).Owners["edge/"+host] != "sea" {
		t.Fatal("frozen publication lost", frozen.Action, frozen.Reason)
	}
	l.domains(0, host)
	if l.step("edge", "SNI").Want.Data != "192.0.2.32:443" {
		t.Fatal("stale backend")
	}
	d.Addresses = []string{"192.0.2.31"}
	l.accept(snap(4, d))
	if _, err := l.engine.Run(l.ctx, old); err == nil {
		t.Fatal("reused old approval")
	}
	l.domains(0, "another.example.com")
	l.accept(snap(5))
	l.restart()
	l.run()
	cleanup := l.step("edge", "SNI")
	if edge.writes != 1 || cleanup.Action != "delete" || cleanup.Mode != "manual" || cleanup.Refs[0].Policy != "review" {
		t.Fatal("lost cleanup authorization", cleanup.Action, cleanup.Mode)
	}
	if _, err := l.engine.Run(l.ctx, controller.Confirmation(cleanup)); err != nil || len(edge.records[host]) != 0 {
		t.Fatal("cleanup failed", err)
	}
}

func TestDomainSharedFreeze(t *testing.T) {
	l := setup(t)
	l.policy(edgeOnly)
	d := route()
	l.accept(snap(1, d))
	l.run()
	l.bind("other", "gw/other", "sea-edge")
	d.Gateway = "gw/other"
	o := snap(1, d)
	o.Source = "other"
	l.accept(o)
	l.run()
	l.domains(0, "else.example.com")
	d.Addresses = []string{"192.0.2.33"}
	sibling := d
	sibling.Host = "independent.example.com"
	o = snap(2, d, sibling)
	o.Source = "other"
	l.accept(o)
	l.restart()
	api := &controller.API{Engine: l.engine}
	setTokens(l, api, map[string]string{"admin-secret": "@admin"})
	l.run()
	for _, row := range *queryStatus(t, api, "/failures", "admin-secret", 200).Failures {
		if row.Owner == "other" && row.Reason == "domain not authorized" {
			t.Fatal("shared freeze attributed to authorized source")
		}
	}
	edge := l.targets["edge"]
	if edge.records[host][0].Data == "192.0.2.33:443" || len(edge.records[sibling.Host]) != 1 {
		t.Fatal("shared freeze escaped name boundary")
	}
	for _, item := range stateOf(t, l).Inventory {
		if item.Host == host && len(item.Refs) != 2 {
			t.Fatal("lost shared references")
		}
	}
	l.accept(snap(2))
	l.run()
	if edge.records[host][0].Data != "192.0.2.33:443" {
		t.Fatal("remaining owner blocked after exit")
	}
}

type domainInFlight struct {
	*target
	start, resume chan struct{}
}

func (a *domainInFlight) Write(ctx context.Context, ch pub.Change) pub.Result {
	close(a.start)
	<-a.resume
	return a.target.Write(ctx, ch)
}

func TestDomainDispatch(t *testing.T) {
	for _, mode := range []string{"auto", "manual"} {
		for _, stage := range []string{"queued", "sent"} {
			t.Run(mode+"/"+stage, func(t *testing.T) {
				l := setup(t)
				edge := l.targets["edge"]
				start, resume := make(chan struct{}), make(chan struct{})
				if stage == "queued" {
					l.ad["edge"] = &preparedTarget{edge, start, resume}
				} else {
					l.ad["edge"] = &domainInFlight{edge, start, resume}
				}
				l.policy(func(p *plan.Policy) { edgeOnly(p); p.Mode = mode })
				l.accept(snap(1, route()))
				token := ""
				if mode == "manual" {
					token = controller.Confirmation(l.step("edge", "SNI"))
				}
				done := make(chan error, 1)
				go func() { _, err := l.engine.Run(l.ctx, token); done <- err }()
				select {
				case <-start:
				case <-time.After(5 * time.Second):
					t.Fatal("dispatch not reached")
				}
				l.domains(0, "else.example.com")
				close(resume)
				err := <-done
				l.restart()
				l.run()
				state := stateOf(t, l)
				if stage == "queued" {
					if edge.writes != 0 || len(state.Inventory) != 0 || mode == "manual" && err == nil {
						t.Fatal("revoked queued write", err)
					}
				} else {
					if err != nil || edge.writes != 1 || len(state.Inventory) != 1 {
						t.Fatal("sent write not settled", err)
					}
					for _, item := range state.Inventory {
						if item.Last.Status != pub.Verified || item.RemoteID == "" {
							t.Fatal("lost receipt")
						}
					}
				}
			})
		}
	}
}
