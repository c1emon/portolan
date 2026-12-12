package integration

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/c1emon/portolan/internal/agent"
	"github.com/c1emon/portolan/internal/config"
	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
	"github.com/c1emon/portolan/internal/store"
)

const host = "blog.example.com"

type target struct {
	scope                             string
	types                             []string
	records                           map[string][]pub.Member
	writes                            int
	fail, unknown, loseProof, pending bool
	rejectType                        string
}

func (a *target) Scope(context.Context) (string, error) { return a.scope, nil }
func (a *target) Types() []string                       { return a.types }
func (a *target) Read(_ context.Context, h string) (pub.View, error) {
	return pub.View{Members: slices.Clone(a.records[h]), Pending: a.pending}, nil
}
func (a *target) Write(_ context.Context, c pub.Change) pub.Result {
	a.writes++
	if a.fail || c.Want != nil && c.Want.Type == a.rejectType {
		return pub.Result{Status: pub.Rejected, Reason: "simulated failure"}
	}
	ms := a.records[c.Host]
	n := slices.IndexFunc(ms, func(m pub.Member) bool { return m.ID == c.ID })
	id := c.ID
	if c.Want == nil {
		if n >= 0 {
			ms = slices.Delete(ms, n, n+1)
		}
	} else if n >= 0 {
		ms[n].Value = *c.Want
	} else {
		id = fmt.Sprintf("record-%d", a.writes)
		proof := c.Proof
		if a.loseProof {
			proof = ""
		}
		ms = append(ms, pub.Member{ID: id, Proof: proof, Value: *c.Want})
	}
	a.records[c.Host] = ms
	if a.unknown {
		return pub.Result{Status: pub.Unknown}
	}
	return pub.Result{Status: pub.Written, ID: id}
}

type lab struct {
	t       *testing.T
	ctx     context.Context
	cfg     config.Controller
	db      store.DB
	engine  *controller.Engine
	targets map[string]*target
	ad      map[string]pub.Adapter
	dbpath  string
}

func setup(t *testing.T) *lab {
	t.Helper()
	return exampleLab(t, "testdata/controller.json")
}
func exampleLab(t *testing.T, path string) *lab {
	l := &lab{t: t, ctx: t.Context(), targets: map[string]*target{}, ad: map[string]pub.Adapter{}, dbpath: filepath.Join(t.TempDir(), "controller.db")}
	if e := config.Read(path, &l.cfg); e != nil {
		t.Fatal(e)
	}
	for id, v := range l.cfg.Platform.Targets {
		types := []string{"A", "AAAA", "CNAME"}
		if v.Type == "caddy" {
			types = []string{"SNI"}
		}
		a := &target{scope: id, types: types, records: map[string][]pub.Member{}}
		l.targets[id] = a
		l.ad[id] = a
		if v.Type == "rfc2136" {
			l.ad[id] = &markerTarget{target: a}
		}
	}
	l.open()
	t.Cleanup(func() { l.db.Close() })
	return l
}
func (l *lab) open() {
	var e error
	l.db, e = store.Open(l.dbpath)
	if e != nil {
		l.t.Fatal(e)
	}
	l.engine, e = controller.Open(l.db)
	if e != nil {
		l.t.Fatal(e)
	}
	l.configure()
}
func (l *lab) configure() {
	l.t.Helper()
	if e := l.engine.Configure(l.ctx, l.cfg.Platform, l.ad); e != nil {
		l.t.Fatal(e)
	}
}
func (l *lab) restart() { l.db.Close(); l.open() }
func route() p.Declaration {
	return p.Declaration{Ref: p.Ref{Object: "fxep/blog", Parent: "gateway/public:app-https:0", Host: host}, Gateway: "gateway/public", Listener: "app-https", Addresses: []string{"192.0.2.1", "2001:db8::1"}}
}
func snap(v uint64, ds ...p.Declaration) p.Snapshot {
	s := p.Snapshot{Format: p.IndependentFormat, Source: "sea", Version: v, Synced: true, Ready: slices.Clone(ds)}
	if len(ds) > 0 {
		s.Backends = []p.Backend{{Name: "sea-gateway", Object: ds[0].Gateway, Gateway: ds[0].Gateway, Addresses: ds[0].Addresses}}
	}
	for i := range s.Ready {
		s.Ready[i].Addresses = nil
	}
	s.Complete()
	return s
}
func (l *lab) accept(s p.Snapshot) {
	l.t.Helper()
	if s.Source == "sea" && len(s.Backends) > 0 && s.Backends[0].Name == "sea-gateway" && l.cfg.Platform.BackendSources["vip"].Source == "sea" {
		s.Backends[0].Name = l.cfg.Platform.Bindings[0].DefaultBackend
	}
	if s.Source != "sea" && len(s.Backends) > 0 && s.Backends[0].Name == "sea-gateway" {
		s.Backends[0].Name = s.Source + "-gateway"
	}
	s.Complete()
	if e := l.engine.Accept(s.Source, s); e != nil {
		l.t.Fatal(e)
	}
}
func (l *lab) run() plan.Report {
	l.t.Helper()
	r, e := l.engine.Run(l.ctx, "")
	if e != nil {
		l.t.Fatal(e)
	}
	return r
}
func (l *lab) step(id, typ string) plan.Step {
	l.t.Helper()
	for _, s := range l.engine.Plan(l.ctx).Steps {
		if s.Target == id && s.Type == typ {
			return s
		}
	}
	l.t.Fatalf("missing %s %s", id, typ)
	return plan.Step{}
}
func (l *lab) policy(fn func(*plan.Policy)) {
	p := l.cfg.Platform.Policies["sea-edge"]
	fn(&p)
	l.cfg.Platform.Policies["sea-edge"] = p
	l.configure()
}
func (l *lab) bind(source, gateway, policy string) {
	name := source + "-gateway"
	entrance := "edge"
	if gateway != "gateway/public" {
		entrance = source
	}
	l.cfg.Platform.BackendSources[name] = plan.BackendSource{Source: source, Gateway: gateway}
	l.cfg.Platform.Bindings = append(l.cfg.Platform.Bindings, plan.Binding{Entrance: entrance, DefaultBackend: name, AllowedBackends: []string{name}, Source: source, Gateway: gateway, Listener: "app-https", DefaultPolicy: policy, AllowedPolicies: []string{policy}})
	l.configure()
}
func TestSeaLifecycle(t *testing.T) {
	l := setup(t)
	d := route()
	l.accept(snap(1, d))
	r := l.engine.Plan(l.ctx)
	if len(r.Steps) != 4 {
		t.Fatalf("example plan: %+v", r)
	}
	cf := l.step("public", "CNAME")
	if cf.Want.Data != "ingress.example.net" || cf.Want.TTL != 1 || cf.Want.Proxied || cf.Refs[0].Object != d.Object {
		t.Fatal(cf)
	}
	edge := l.targets["edge"]
	edge.pending = true
	l.run()
	if len(l.targets["public"].records[host]) != 0 || len(l.targets["internal"].records[host]) != 2 {
		t.Fatal("dependency or independent DNS not respected")
	}
	edge.pending = false
	l.run()
	shared := d
	shared.Object = "fxep/alias"
	l.accept(snap(2, d, shared))
	l.run()
	public := l.targets["public"]
	if public.writes != 1 || len(edge.records[host]) != 1 {
		t.Fatal("unexpected publication count")
	}
	edge.records[host] = nil
	l.run()
	if edge.writes != 2 || public.writes != 1 {
		t.Fatal("drift repair required a new snapshot or rewrote public DNS")
	}
	d.Addresses = []string{"192.0.2.2"}
	l.accept(snap(3, d))
	l.run()
	if public.writes != 1 || edge.records[host][0].Data != "192.0.2.2:443" {
		t.Fatal("VIP change propagation")
	}
	internal := l.targets["internal"]
	manual := pub.Member{ID: "manual", Value: pub.Value{Type: "A", Data: "192.0.2.250", TTL: 60}}
	internal.records[host] = append(internal.records[host], manual)
	l.accept(snap(4))
	l.run()
	if len(edge.records[host])+len(public.records[host]) != 0 || !slices.Equal(internal.records[host], []pub.Member{manual}) || len(l.run().Steps) != 0 {
		t.Fatal("withdrawal failed to converge or changed manual record")
	}
}
func TestSnapshotCredentialMismatchAndVersionConflict(t *testing.T) {
	l := setup(t)
	api := &controller.API{Engine: l.engine}
	setTokens(l, api, map[string]string{"first-token": "sea", "second-token": "other"})
	srv := httptest.NewServer(api)
	defer srv.Close()
	db, err := store.Open(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	reporter := agent.Reporter{DB: db, HTTP: srv.Client(), URL: srv.URL, Token: "second-token"}
	s := snap(0, route())
	if err := reporter.Report(l.ctx, s); !errors.Is(err, agent.ErrUnauthorized) {
		t.Fatalf("snapshot sent with another source's credential: %v", err)
	}
	// A stale version sent by the correct source remains a conflict.
	l.accept(snap(2))
	reporter.Token = "first-token"
	if err := reporter.Report(l.ctx, s); err == nil || errors.Is(err, agent.ErrUnauthorized) || !strings.Contains(err.Error(), "409") {
		t.Fatalf("stale snapshot sent with the matching credential: %v", err)
	}
}

func TestAuthenticatedSnapshotsAndRestart(t *testing.T) {
	l := setup(t)
	api := &controller.API{Engine: l.engine, Wake: make(chan struct{}, 1)}
	setTokens(l, api, map[string]string{"source-secret": "sea", "admin-secret": "@admin"})
	srv := httptest.NewServer(api)
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "agent.db")
	send := func(s p.Snapshot) error {
		db, e := store.Open(path)
		if e != nil {
			return e
		}
		defer db.Close()
		r := agent.Reporter{DB: db, HTTP: srv.Client(), URL: srv.URL, Token: "source-secret"}
		return r.Report(l.ctx, s)
	}
	s := snap(0, route())
	if e := send(s); e != nil {
		t.Fatal(e)
	}
	l.restart()
	api.Engine = l.engine
	setTokens(l, api, map[string]string{"source-secret": "sea", "admin-secret": "@admin"})
	if e := send(s); e != nil {
		t.Fatal(e)
	}
	s.Version = 1
	if e := l.engine.Accept("sea", s); e != nil {
		t.Fatal("version not stable:", e)
	}
	if e := l.engine.Accept("other", s); e == nil {
		t.Fatal("source mismatch accepted")
	}
	if e := l.engine.Accept("sea", snap(1)); e == nil {
		t.Fatal("same version different content accepted")
	}
	if e := send(snap(0)); e != nil {
		t.Fatal(e)
	}
	if e := l.engine.Accept("sea", s); e == nil {
		t.Fatal("stale snapshot accepted")
	}
	req, _ := http.NewRequest("POST", srv.URL+"/adopt", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer source-secret")
	resp, e := srv.Client().Do(req)
	if e != nil {
		t.Fatal(e)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatal(resp.StatusCode)
	}
}
func TestManualAdoptionAndModes(t *testing.T) {
	l := setup(t)
	l.policy(func(p *plan.Policy) { p.Mode = "manual" })
	d := route()
	l.accept(snap(1, d))
	cf := l.targets["public"]
	w := *l.step("public", "CNAME").Want
	cf.records[host] = []pub.Member{{ID: "hand", Value: w}}
	l.run()
	if l.targets["edge"].writes != 0 || cf.writes != 0 {
		t.Fatal("manual preview wrote")
	}
	s := l.step("public", "CNAME")
	token := controller.Confirmation(s)
	cf.records[host][0].TTL = 600
	if l.engine.Adopt(l.ctx, token) == nil {
		t.Fatal("stale confirmation accepted")
	}

	if _, e := l.engine.Run(l.ctx, controller.Confirmation(l.step("edge", "SNI"))); e != nil {
		t.Fatal(e)
	}
	if e := l.engine.Adopt(l.ctx, controller.Confirmation(l.step("public", "CNAME"))); e != nil {
		t.Fatal(e)
	}
	if _, e := l.engine.Run(l.ctx, controller.Confirmation(l.step("public", "CNAME"))); e != nil {
		t.Fatal(e)
	}
	if cf.records[host][0].ID != "hand" || cf.records[host][0].Value != w {
		t.Fatal("adopted wrong object")
	}
	l.policy(func(p *plan.Policy) { p.Mode = "auto" })
	l.run()
	l.policy(func(p *plan.Policy) { delete(p.Targets, "internal") })
	l.policy(func(p *plan.Policy) { p.Mode = "manual" })
	l.run()
	if len(l.targets["internal"].records[host]) != 2 {
		t.Fatal("queued delete escaped manual mode")
	}
	l.policy(func(p *plan.Policy) { p.Mode = "auto"; p.Retired = true })
	l.run()
	if len(cf.records[host]) != 0 || len(l.targets["internal"].records[host]) != 0 {
		t.Fatal("retirement incomplete")
	}
}
func TestRestartUnknownCreate(t *testing.T) {
	for _, proof := range []bool{true, false} {
		t.Run(fmt.Sprint(proof), func(t *testing.T) {
			l := setup(t)
			edge := l.targets["edge"]
			edge.unknown = true
			edge.loseProof = !proof
			l.accept(snap(1, route()))
			l.run()
			l.restart()
			l.run()
			if edge.writes != 1 {
				t.Fatal("replayed unknown create")
			}
			if proof != (l.step("edge", "SNI").Action == "none") || proof != (l.targets["public"].writes == 1) {
				t.Fatal("ownership or dependency mismatch")
			}
			l.accept(snap(2))
			l.run()
			if proof != (len(edge.records[host]) == 0) {
				t.Fatal("unsafe cleanup")
			}
		})
	}
}
func TestBindingsAndCapability(t *testing.T) {
	l := setup(t)
	l.accept(snap(1, route()))
	l.run()
	old := l.targets["public"]
	renew := *old
	l.ad["public"] = &renew
	l.configure()
	l.run()
	if renew.writes != 1 {
		t.Fatal("credential rotation caused write")
	}
	newTarget := renew
	newTarget.scope = "another-zone"
	l.ad["public"] = &newTarget
	if e := l.engine.Configure(l.ctx, l.cfg.Platform, l.ad); e == nil {
		t.Fatal("rebound active ID")
	}
	l.ad["public"] = &renew
	for _, id := range []string{"edge", "public"} {
		l.cfg.Platform.Targets["alias"] = l.cfg.Platform.Targets[id]
		l.ad["alias"] = l.ad[id]
		if err := l.engine.Configure(l.ctx, l.cfg.Platform, l.ad); err == nil || !strings.Contains(err.Error(), "overlapping target scopes") {
			t.Fatalf("%s overlap: %v", id, err)
		}
		delete(l.ad, "alias")
		delete(l.cfg.Platform.Targets, "alias")
	}
	limited := renew
	limited.types = []string{"A", "AAAA"}
	l.ad["public"] = &limited
	if e := l.engine.Configure(l.ctx, l.cfg.Platform, l.ad); e == nil || !strings.Contains(e.Error(), "CNAME") {
		t.Fatal("unsupported type not rejected")
	}
	if l.step("public", "CNAME").Action != "none" {
		t.Fatal("lost last valid configuration")
	}
}
func TestWaitingAndUnauthorized(t *testing.T) {
	l := setup(t)
	d := route()
	l.accept(snap(1, d))
	l.run()
	w := snap(2)
	w.Waiting = []p.Pending{{Ref: p.Ref{Object: d.Object, Parent: d.Parent}, Reason: "generation"}}
	l.accept(w)
	l.run()
	l.restart()
	if len(l.targets["edge"].records[host]) != 1 {
		t.Fatal("withdrew pending route")
	}
	d.Policy = "forbidden"
	l.accept(snap(3, d))
	r := l.run()
	if len(r.Issues) == 0 || l.targets["edge"].writes != 1 {
		t.Fatal("unauthorized policy did not preserve state")
	}
	l.cfg.Platform.Bindings = nil
	l.configure()
	if len(l.run().Issues) == 0 || l.targets["edge"].writes != 1 {
		t.Fatal("lost publication on accidental mismatch")
	}
}
func TestTransfer(t *testing.T) {
	l := setup(t)
	l.bind("other", "gateway/public", "sea-edge")
	d := route()
	l.accept(snap(1, d))
	l.run()
	s := snap(1, d)
	s.Source = "other"
	s.Backends[0].Addresses = []string{"192.0.2.8"}
	l.accept(s)
	if l.step("edge", "SNI").Action != "conflict" {
		t.Fatal("competition ignored")
	}
	entry := "edge/" + d.Host
	if e := l.engine.Transfer(l.ctx, entry, "sea", "other"); e != nil {
		t.Fatal(e)
	}
	l.accept(snap(2, d))
	s.Version++
	s.Backends[0].Addresses = []string{"192.0.2.9"}
	l.accept(s)
	l.restart()
	l.run()
	if l.targets["edge"].records[host][0].Data != "192.0.2.9:443" {
		t.Fatal("old source blocked new owner")
	}
	l.accept(snap(3))
	l.run()
	if len(l.targets["edge"].records[host]) != 1 {
		t.Fatal("old source withdrew new owner")
	}
	l.accept(snap(4, d))
	s.Ready = nil
	s.Version++
	l.accept(s)
	l.run()
	if len(l.targets["edge"].records[host]) != 0 {
		t.Fatal("ownership reverted")
	}
}

func TestDNSMigrationRecovery(t *testing.T) {
	for _, back := range []bool{false, true} {
		t.Run(fmt.Sprint("switch-back-", back), func(t *testing.T) {
			l := setup(t)
			pubTarget := l.targets["public"]
			addresses := func(p *plan.Policy) {
				p.Targets["public"] = plan.Options{Record: &plan.Record{Mode: "address", Source: "platform", Addresses: []string{"192.0.2.55", "2001:db8::55"}}}
			}
			l.policy(addresses)
			d := route()
			l.accept(snap(1, d))
			l.run()
			if len(pubTarget.records[host]) != 2 {
				t.Fatal("missing dual stack")
			}
			w := pubTarget.writes
			d.Addresses = []string{"192.0.2.9"}
			l.accept(snap(2, d))
			l.run()
			if pubTarget.writes != w {
				t.Fatal("backend changed platform IP")
			}
			manual := pub.Member{ID: "hand", Value: pub.Value{Type: "A", TTL: 60, Data: "192.0.2.99"}}
			pubTarget.records[host] = append(pubTarget.records[host], manual)
			l.policy(func(p *plan.Policy) { p.Targets["public"] = plan.Options{} })
			l.run()
			if len(pubTarget.records[host]) != 3 || l.step("public", "CNAME").Action != "conflict" {
				t.Fatal("migration started before manual-record preflight")
			}
			pubTarget.records[host] = slices.DeleteFunc(pubTarget.records[host], func(m pub.Member) bool { return m.ID == "hand" })
			pubTarget.rejectType = "CNAME"
			l.run()
			if len(pubTarget.records[host]) != 0 {
				t.Fatal("expected interrupted migration")
			}
			if back {
				l.policy(addresses)
			}
			l.restart()
			pubTarget.rejectType = ""
			l.run()
			for _, m := range pubTarget.records[host] {
				if back == (m.Type == "CNAME") {
					t.Fatal("replayed stale migration")
				}
			}
			if len(pubTarget.records[host]) != map[bool]int{true: 2, false: 1}[back] {
				t.Fatal("missing restart recovery")
			}
		})
	}
}
func TestSharedReferenceConflict(t *testing.T) {
	for _, field := range []string{"mode", "proxy", "ttl", "value"} {
		t.Run(field, func(t *testing.T) {
			l := setup(t)
			l.accept(snap(1, route()))
			l.run()
			alt := plan.Policy{Mode: "auto", Targets: map[string]plan.Options{"public": {DependsOn: "edge", Proxied: new(bool)}, "edge": {}}}
			opts := alt.Targets["public"]
			switch field {
			case "mode":
				alt.Mode = "manual"
			case "proxy":
				v := true
				opts.Proxied = &v
			case "ttl":
				v := 300
				opts.TTL = &v
			case "value":
				opts.Record = &plan.Record{Mode: "cname", Target: "other.example.net"}
			}
			alt.Targets["public"] = opts
			l.cfg.Platform.Policies["alt"] = alt
			l.bind("other", "gw/other", "alt")
			d := route()
			d.Gateway = "gw/other"
			s := snap(1, d)
			s.Source = "other"
			l.accept(s)
			step := l.step("public", "CNAME")
			if step.Action != "conflict" || len(step.Refs) != 2 {
				t.Fatal(step)
			}
			l.run()
			if l.targets["public"].writes != 1 {
				t.Fatal("shared record modified during conflict")
			}
		})
	}
}
func TestIndependentDNSModes(t *testing.T) {
	l := setup(t)
	l.policy(func(p *plan.Policy) {
		p.Targets["public"] = plan.Options{Record: &plan.Record{Mode: "address", Source: "platform", Addresses: []string{"192.0.2.10"}}}
		p.Targets["internal"] = plan.Options{Record: &plan.Record{Mode: "cname", Target: "inside.example.net"}}
	})
	l.accept(snap(1, route()))
	if l.step("public", "A").Want.Data != "192.0.2.10" {
		t.Fatal("public address source")
	}
	w := *l.step("internal", "CNAME").Want
	if w.Data != "inside.example.net" {
		t.Fatal(w)
	}
}

func TestSwitchToManualPolicyProtectsRemovedTarget(t *testing.T) {
	l := setup(t)
	d := route()
	l.accept(snap(1, d))
	l.run()
	l.cfg.Platform.Policies["private"] = plan.Policy{Mode: "manual", Targets: map[string]plan.Options{"internal": {}}}
	l.cfg.Platform.Bindings[0].AllowedPolicies = append(l.cfg.Platform.Bindings[0].AllowedPolicies, "private")
	l.configure()
	d.Policy = "private"
	l.accept(snap(2, d))
	l.run()
	s := l.step("public", "CNAME")
	if s.Mode != "manual" || s.Action != "delete" || len(l.targets["public"].records[host]) != 1 {
		t.Fatal(s)
	}
}
func TestAdoptSingleCloudflareMember(t *testing.T) {
	l := setup(t)
	l.accept(snap(1, route()))
	cf := l.targets["public"]
	value := *l.step("public", "CNAME").Want
	value.Type = "A"
	value.TTL = 1
	cf.records[host] = []pub.Member{{ID: "one", Value: value}, {ID: "two", Value: value}}
	l.policy(func(p *plan.Policy) {
		p.Targets["public"] = plan.Options{Record: &plan.Record{Mode: "address", Source: "platform", Addresses: []string{"192.0.2.30"}}}
	})
	choices := map[string]string{}
	for _, s := range l.engine.Plan(l.ctx).Steps {
		if s.Target == "public" && s.Action == "adopt" {
			choices[s.MemberID] = controller.Confirmation(s)
		}
	}
	if len(choices) != 2 || choices["one"] == choices["two"] {
		t.Fatal("missing per-member confirmations")
	}
	if e := l.engine.Adopt(l.ctx, choices["two"]); e != nil {
		t.Fatal(e)
	}
	l.run()
	if cf.records[host][0].Value != value || cf.records[host][1].ID != "two" || cf.records[host][1].Data != "192.0.2.30" {
		t.Fatal("adoption changed another member")
	}
}
