package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/agent"
	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
	"github.com/c1emon/portolan/internal/source/file"
	"github.com/c1emon/portolan/internal/source/nacos"
	"github.com/c1emon/portolan/internal/store"
)

const aliasHost = "alias.example.com"

func aliasLab(t *testing.T) *lab {
	l := setup(t)
	independent(l)
	f := &l.cfg.Platform
	for _, name := range []string{"alias", "inherit"} {
		pol := plan.Policy{Mode: "auto", Targets: map[string]plan.Options{}}
		dep := ""
		if name == "inherit" {
			dep = "edge"
			pol.Targets[dep] = plan.Options{}
		}
		for _, id := range []string{"public", "internal"} {
			pol.Targets[id] = plan.Options{Record: &plan.Record{Mode: "cname", Source: "declaration"}, DependsOn: dep}
		}
		f.Policies[name] = pol
	}
	f.Bindings[1].AllowedPolicies = []string{"sea-edge", "alias", "inherit"}
	f.Bindings = append(f.Bindings, plan.Binding{Source: "nacos", Entrance: "edge", DefaultPolicy: "alias", AllowedPolicies: []string{"alias", "inherit"}, AllowedBackends: []string{"vip"}})
	l.configure()
	return l
}
func aliasDoc(t *testing.T, v uint64, fields string) p.Snapshot {
	t.Helper()
	s, err := file.Decode(strings.NewReader("publications: [{hostname: " + aliasHost + ", cname: " + host + ", " + fields + "}]"))
	if err != nil {
		t.Fatal(err)
	}
	s.Source = "nacos"
	s.Version = v
	s.Complete()
	return s
}
func TestAliasStrict(t *testing.T) {
	for _, field := range []string{"backend: a, cname: b", "cname: x", "cname: 127.0.0.1", "cname: '*.test'", "cname: ''", "cname: A.test", "requireBackend: false", "inheritRoute: false", "cname: b, inheritRoute: true", "cname: b, requireBackend: 'true'"} {
		if _, err := file.Decode(strings.NewReader("publications: [{hostname: good}, {hostname: x, " + field + "}]")); err == nil {
			t.Fatal(field)
		}
	}
	for _, field := range []string{`"CNAME":"x"`, `"CNAME":"b","Backend":""`, `"RequireBackend":false`, `"CNAME":"b","RequireBackend":null`, `"CNAME":"b","Port":0`, `"CNAME":"b","InheritRoute":true`} {
		if p.DecodeSnapshot([]byte(`{"Format":3,"Waiting":[],"Backends":[],"Ready":[{"Object":"a","Host":"x",`+field+`}]}`), new(p.Snapshot)) == nil {
			t.Fatal(field)
		}
	}
	s, e := file.Decode(strings.NewReader("publications: [{hostname: x, backend: vip}, {hostname: y, cname: x}]"))
	if e != nil || len(s.Ready) != 2 {
		t.Fatal(s, e)
	}
}
func TestAliasDisk(t *testing.T) {
	for _, src := range []string{"file", "nacos"} {
		t.Run(src, func(t *testing.T) {
			db, e := store.Open(filepath.Join(t.TempDir(), "db"))
			if e != nil {
				t.Fatal(e)
			}
			defer db.Close()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var s p.Snapshot
				if json.NewDecoder(r.Body).Decode(&s) != nil || s.Validate() != nil {
					t.Error("wire")
				}
				w.WriteHeader(204)
			}))
			defer srv.Close()
			for i, field := range []string{"empty", "", "requireBackend: false, inheritRoute: false", "requireBackend: true", "requireBackend: true, inheritRoute: true", "empty"} {
				s := aliasDoc(t, 0, "")
				if field == "empty" {
					s.Ready = []p.Declaration{}
				} else {
					s = aliasDoc(t, 0, field)
				}
				s.Source = src
				r := agent.Reporter{DB: db, HTTP: srv.Client(), URL: srv.URL}
				v, e := r.ReportVersion(t.Context(), s)
				if e != nil || v != []uint64{1, 2, 2, 3, 4, 5}[i] {
					t.Fatal(v, e)
				}
				var disk p.Snapshot
				if db.Load("snapshot", &disk) != nil || disk.Format != map[bool]int{true: 3, false: 4}[i == 0] || i > 0 && disk.Validate() == nil {
					t.Fatal(disk.Format)
				}
			}
		})
	}
}
func TestAliasPolicyAndReplay(t *testing.T) {
	l := aliasLab(t)
	f := &l.cfg.Platform
	if stateOf(t, l).Format != 3 {
		t.Fatal("premature upgrade")
	}
	s := aliasDoc(t, 1, "")
	l.accept(s)
	l.restart()
	l.accept(aliasDoc(t, 1, "requireBackend: false"))
	if !reflect.DeepEqual(s, stateOf(t, l).Sources["nacos"].Snapshot) {
		t.Fatal("replay")
	}
	l.run()
	for id, ttl := range map[string]int{"public": 1, "internal": 60} {
		ms := l.targets[id].records[aliasHost]
		if len(ms) != 1 || ms[0].TTL != ttl || ms[0].Proxied != (id == "public") || ms[0].Data != host {
			t.Fatal(id, ms)
		}
	}
	if l.targets["edge"].writes != 0 {
		t.Fatal("unexpected route")
	}
	rec := f.Policies["alias"].Targets["public"].Record
	for _, bad := range []plan.Record{{Mode: "cname", Target: host}, {Mode: "cname", Source: "declaration", Target: host}, {Mode: "address", Source: "backend"}} {
		original := *rec
		*rec = bad
		if l.engine.Configure(l.ctx, *f, l.ad) == nil {
			t.Fatal(bad)
		}
		*rec = original
	}
	s.Version++
	s.Ready[0].Policy = "sea-edge"
	l.accept(s)
	l.restart()
	if len(l.run().Issues) == 0 || l.targets["public"].writes != 1 {
		t.Fatal("rejected replacement")
	}
	s.Version++
	s.Ready = nil
	l.accept(s)
	l.run()
	l.restart()
	if stateOf(t, l).Format != 4 || len(stateOf(t, l).Inventory) != 0 {
		t.Fatal("cleanup")
	}
}

const inheritFields = "policy: inherit, requireBackend: true, inheritRoute: true"

func service(v uint64) p.Snapshot {
	return p.Snapshot{Format: 3, Source: "file", Version: v, Synced: true, Ready: []p.Declaration{{Ref: p.Ref{Host: host, Object: host}, Backend: "vip"}}}
}
func seaAddress(v uint64, ip string, port int) p.Snapshot {
	s := snap(v)
	if ip != "" {
		s.Backends = []p.Backend{{Name: "vip", Gateway: "gateway/public", Object: "gateway/public", Addresses: []string{ip}, Port: port}}
	}
	return s
}
func TestAliasDependencies(t *testing.T) {
	for _, fields := range []string{"requireBackend: true", inheritFields} {
		t.Run(fields, func(t *testing.T) {
			l := aliasLab(t)
			s := aliasDoc(t, 1, fields)
			l.accept(s)
			l.run()
			l.restart()
			l.accept(service(1))
			l.run()
			if len(stateOf(t, l).Inventory) != 0 {
				t.Fatal("published without address")
			}
			l.accept(seaAddress(1, "192.0.2.2", 8443))
			l.run()
			edge, pub := l.targets["edge"], l.targets["public"]
			if len(pub.records[aliasHost]) != 1 || pub.records[host][0].Data != "ingress.example.net" {
				t.Fatal("missing alias", l.engine.Plan(l.ctx).Issues)
			}
			inherit := fields == inheritFields
			if (len(edge.records[aliasHost]) == 1) != inherit || inherit && edge.records[aliasHost][0].Data != "192.0.2.2:8443" {
				t.Fatal("SNI")
			}
			writes := pub.writes
			l.accept(seaAddress(2, "", 0))
			l.run()
			l.restart()
			if len(pub.records[aliasHost]) != 1 {
				t.Fatal("lost alias")
			}
			l.accept(seaAddress(3, "192.0.2.3", 0))
			l.run()
			if pub.writes != writes || inherit && edge.records[aliasHost][0].Data != "192.0.2.3:443" {
				t.Fatal("migration")
			}
			gone := service(2)
			gone.Ready = nil
			l.accept(gone)
			l.run()
			if len(pub.records[aliasHost]) != 1 {
				t.Fatal("withdrawal propagated")
			}
			s.Version++
			s.Ready = nil
			l.accept(s)
			l.run()
			if len(stateOf(t, l).Inventory) != 0 {
				t.Fatal("withdrawal blocked")
			}
		})
	}
}
func TestAliasCandidate(t *testing.T) {
	l := aliasLab(t)
	b := &l.cfg.Platform.Bindings[2]
	b.AllowedBackends = nil
	l.configure()
	s := aliasDoc(t, 1, inheritFields)
	l.accept(s)
	l.restart()
	if len(stateOf(t, l).Sources["nacos"].Candidates) != 1 {
		t.Fatal("candidate lost")
	}
	l.accept(service(1))
	l.accept(seaAddress(1, "192.0.2.2", 0))
	l.run()
	b.AllowedBackends = []string{"vip"}
	l.configure()
	l.restart()
	l.run()
	if len(l.targets["edge"].records[aliasHost]) > 0 || len(stateOf(t, l).Sources["nacos"].Active) != 0 {
		t.Fatal("promoted without replay")
	}
	l.accept(s)
	l.run()
	b.AllowedBackends = nil
	l.configure()
	l.accept(seaAddress(2, "192.0.2.3", 0))
	l.run()
	if got := l.targets["edge"].records[aliasHost]; len(got) != 1 || got[0].Data != "192.0.2.2:443" {
		t.Fatal("freeze", got)
	}
	b.AllowedBackends = []string{"vip"}
	l.configure()
	l.run()
	if l.targets["edge"].records[aliasHost][0].Data != "192.0.2.3:443" {
		t.Fatal("unfreeze")
	}
}
func TestAliasReplacement(t *testing.T) {
	l := aliasLab(t)
	a := l.ad["internal"].(*markerTarget)
	l.accept(service(1))
	l.accept(seaAddress(1, "192.0.2.1", 0))
	l.accept(aliasDoc(t, 1, inheritFields))
	l.run()
	s := aliasDoc(t, 2, "")
	s.Ready[0].CNAME = "new.example.net"
	a.occupied = true
	l.accept(s)
	l.run()
	l.restart()
	if len(l.targets["edge"].records[aliasHost]) != 1 {
		t.Fatal("early cleanup")
	}
	a.occupied = false
	l.run()
	if len(l.targets["edge"].records[aliasHost]) != 0 || len(l.targets["edge"].records[host]) != 1 {
		t.Fatal("wrong cleanup")
	}
}
func TestAliasCycle(t *testing.T) {
	l := aliasLab(t)
	s := aliasDoc(t, 1, "")
	l.accept(s)
	l.run()
	back := service(1)
	d := &back.Ready[0]
	d.Backend = ""
	d.Policy = "alias"
	d.CNAME = aliasHost
	l.accept(back)
	if got := l.step("public", "CNAME"); got.Action != "conflict" || !strings.Contains(got.Reason, aliasHost) {
		t.Fatal(got.Action, got.Reason)
	}
	s.Version++
	s.Ready[0].CNAME = "external.example.net"
	l.targets["public"].fail = true
	l.accept(s)
	l.run()
	if len(l.targets["public"].records[host]) != 0 || len(l.targets["internal"].records[host]) != 1 {
		t.Fatal("temporary cycle or view leakage")
	}
	l.targets["public"].fail = false
	if _, err := l.engine.Run(l.ctx, controller.Confirmation(l.step("public", "CNAME"))); err != nil {
		t.Fatal(err)
	}
	l.run()
	if len(l.targets["public"].records[host]) != 1 {
		t.Fatal("not released")
	}
}

func TestAliasExamples(t *testing.T) {
	t.Setenv("CF_DNS_TOKEN", "test")
	for _, dir := range []string{"file", "nacos"} {
		t.Run(dir, func(t *testing.T) {
			path := filepath.Join("../../examples", dir)
			l := exampleLab(t, filepath.Join(path, "controller-alias.json"))
			for _, ref := range l.cfg.SourceCredentials {
				t.Setenv(ref, ref)
			}
			t.Setenv(l.cfg.AdminCredential, "admin")
			if _, err := l.cfg.Adapters(); err != nil {
				t.Fatal(err)
			}
			read := func(name string) p.Snapshot {
				s, e := (file.Reader{Path: filepath.Join("../../examples/file", name), Source: "infra-file"}).Read()
				if e != nil {
					t.Fatal(e)
				}
				s.Version = 1
				return s
			}
			if dir == "file" {
				s := read("aliases.yaml")
				l.accept(s)
				r := l.run()
				if len(r.Steps) != 1 || r.Steps[0].Type != "CNAME" || r.Steps[0].Want.TTL != 300 {
					t.Fatal(r.Issues)
				}
				return
			}
			l.accept(read("services.yaml"))
			raw, err := os.ReadFile(filepath.Join(path, "aliases.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "POST" {
					w.Write([]byte(`{"accessToken":"test","tokenTtl":3600}`))
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]string{"content": string(raw)}})
			}))
			defer srv.Close()
			reader, err := nacos.NewReader(srv.URL, "public", "group", "services.yaml", "test", "test")
			if err != nil {
				t.Fatal(err)
			}
			doc, err := reader.Read(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			s, err := file.Decode(strings.NewReader(doc))
			if err != nil {
				t.Fatal(err)
			}
			s.Source = "infra-nacos"
			s.Version = 1
			l.accept(s)
			srv.Close()
			if _, err := reader.Read(t.Context()); err == nil {
				t.Fatal("expected read failure")
			}
			api := controller.API{Engine: l.engine, Wake: make(chan struct{}, 1)}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- api.Reconcile(ctx, 50*time.Millisecond, nil) }()
			eventually(t, func() bool {
				st := stateOf(t, l)
				return st.Inventory["public/guide.example.com/CNAME/0"].Confirmed != nil && st.Inventory["public/help.example.com/CNAME/0"].Confirmed != nil
			})
			cancel()
			if err := <-done; err != context.Canceled {
				t.Fatal(err)
			}
			if l.targets["edge"].records["guide.example.com"][0].Data != "192.0.2.25:8443" || l.targets["public"].records["guide.example.com"][0].Data != "wiki.example.com" || l.targets["edge"].writes != 2 || l.targets["public"].writes != 4 {
				t.Fatal("unexpected routes or retries", l.targets["edge"].writes, l.targets["public"].writes, l.targets["edge"].records["guide.example.com"][0].Data)
			}
		})
	}
}

func TestAliasApproval(t *testing.T) {
	for _, fields := range []string{"requireBackend: true", inheritFields} {
		l := aliasLab(t)
		l.accept(service(1))
		l.accept(seaAddress(1, "192.0.2.1", 0))
		l.run()
		s := aliasDoc(t, 1, fields)
		name := "alias"
		if s.Ready[0].InheritRoute {
			name = "inherit"
		}
		pol := l.cfg.Platform.Policies[name]
		pol.Mode = "manual"
		l.cfg.Platform.Policies[name] = pol
		l.configure()
		l.accept(s)
		token := func() string {
			for _, step := range l.engine.Plan(l.ctx).Steps {
				if step.Host == aliasHost && step.Action == "create" && (step.Target == "edge" || name == "alias") {
					return controller.Confirmation(step)
				}
			}
			t.Fatal("missing approval")
			return ""
		}
		before := token()
		l.accept(s)
		l.restart()
		if token() != before {
			t.Fatal("replay changed grant")
		}
		l.accept(seaAddress(2, "192.0.2.2", 0))
		l.accept(seaAddress(3, "192.0.2.1", 0))
		l.restart()
		if token() == before {
			t.Fatal("ABA reused grant")
		}
		before = token()
		gone := service(2)
		gone.Ready = nil
		l.accept(gone)
		l.accept(service(3))
		l.restart()
		if token() == before {
			t.Fatal("reused withdrawn grant")
		}
		if _, err := l.engine.Run(l.ctx, before); err == nil {
			t.Fatal("accepted stale confirmation")
		}
	}
}
func TestAliasShared(t *testing.T) {
	l := aliasLab(t)
	b := l.cfg.Platform.Bindings[2]
	b.Source = "second"
	b.Entrance = "second"
	l.cfg.Platform.Bindings = append(l.cfg.Platform.Bindings, b)
	l.configure()
	a := aliasDoc(t, 1, "requireBackend: true")
	l.accept(a)
	bdoc := aliasDoc(t, 1, "")
	bdoc.Source = "second"
	l.accept(bdoc)
	if step := l.step("public", "CNAME"); step.Action != "conflict" || len(step.Refs) != 2 {
		t.Fatal(step.Action)
	}
	l.accept(service(1))
	l.accept(seaAddress(1, "192.0.2.1", 0))
	bdoc.Version++
	bdoc.Ready[0].RequireBackend = true
	l.accept(bdoc)
	l.run()
	if len(l.targets["public"].records[aliasHost]) != 0 {
		t.Fatal("borrowed readiness")
	}
	bdoc.Ready = nil
	bdoc.Version++
	l.accept(bdoc)
	l.run()
	if len(l.targets["public"].records[aliasHost]) != 1 {
		t.Fatal("stuck")
	}
	a.Version++
	a.Ready = nil
	l.accept(a)
	l.run()
	if len(l.targets["public"].records[aliasHost]) != 0 {
		t.Fatal("last reference")
	}
}
func TestAliasAddressSwitch(t *testing.T) {
	l := aliasLab(t)
	l.accept(service(1))
	l.accept(seaAddress(1, "192.0.2.1", 0))
	l.run()
	s := service(2)
	d := &s.Ready[0]
	d.Backend = ""
	d.CNAME = "external.example.net"
	d.Policy = "alias"
	l.accept(s)
	l.run()
	l.restart()
	if len(l.targets["edge"].records[host]) != 1 || l.targets["internal"].records[host][0].Type != "A" {
		t.Fatal("early removal")
	}
	s.Version++
	s.Ready = nil
	l.accept(s)
	l.run()
	if len(stateOf(t, l).Inventory) > 0 {
		t.Fatal("explicit withdrawal blocked")
	}
}
func TestAliasViews(t *testing.T) {
	dns := func(zone string) plan.Target { return plan.Target{Type: "rfc2136", Zone: zone, View: "local"} }
	f := plan.Platform{Targets: map[string]plan.Target{"first": dns("example.com"), "second": dns("example.com"), "child": dns("child.example.com")}}
	if f.DirectDNS("first", host) != "first" || f.DirectDNS("first", "a.child.example.com") != "child" {
		t.Fatal("wrong authority")
	}
	f.Targets["other"] = dns("child.example.com")
	if f.DirectDNS("first", "a.child.example.com") != "" {
		t.Fatal("ambiguous authority")
	}
}
func TestAliasAdopt(t *testing.T) {
	l := aliasLab(t)
	l.targets["public"].records[aliasHost] = []pub.Member{{ID: "manual", Value: pub.Value{Type: "CNAME", Data: host, TTL: 1, Proxied: true}}}
	l.accept(aliasDoc(t, 1, ""))
	l.run()
	s := l.step("public", "CNAME")
	if s.Action != "adopt" || l.targets["public"].writes != 0 {
		t.Fatal(s.Action)
	}
	if err := l.engine.Adopt(l.ctx, controller.Confirmation(s)); err != nil {
		t.Fatal(err)
	}
	if l.step("public", "CNAME").Action != "none" {
		t.Fatal("not adopted")
	}
}

func TestAliasStorageBoundary(t *testing.T) {
	l := aliasLab(t)
	s := aliasDoc(t, 1, "policy: sea-edge")
	if err := l.db.Close(); err != nil {
		t.Fatal(err)
	}
	if l.engine.Accept(s.Source, s) == nil {
		t.Fatal("accepted failed save")
	}
	l.open()
	if stateOf(t, l).Format != 3 {
		t.Fatal("partial upgrade")
	}
	l.accept(s)
	st := stateOf(t, l)
	if st.Format != 4 || len(st.Sources[s.Source].Active) != 0 || st.Sources[s.Source].Snapshot.Format != 3 {
		t.Fatal("rejected envelope")
	}
	for _, format := range []int{3, 5} {
		st.Format = format
		if l.db.Save("controller", st) != nil {
			t.Fatal("save")
		}
		if _, err := controller.Open(l.db); err == nil {
			t.Fatal("accepted incompatible controller")
		}
		disk := s
		disk.Format = format
		if l.db.Save("snapshot", disk) != nil {
			t.Fatal("save")
		}
		if _, err := (agent.Reporter{DB: l.db}).State(s.Source); err == nil {
			t.Fatal("accepted incompatible agent")
		}
	}
	old := s
	old.Ready = []p.Declaration{}
	if l.db.Save("snapshot", old) != nil {
		t.Fatal("save")
	}
	r := agent.Reporter{DB: l.db}
	if _, err := r.ReportWithState(t.Context(), s, func(s p.Snapshot) any {
		if s.Format != 3 {
			t.Fatal("checkpoint")
		}
		return make(chan int)
	}); err == nil {
		t.Fatal("expected serialization failure")
	}
	var got p.Snapshot
	if l.db.Load("snapshot", &got) != nil || !reflect.DeepEqual(got, old) {
		t.Fatal("non-atomic batch")
	}
}

type aliasDelay struct {
	*target
	started, resume chan struct{}
}

func (a *aliasDelay) Write(ctx context.Context, ch pub.Change) pub.Result {
	a.writes++
	close(a.started)
	select {
	case <-ctx.Done():
	case <-a.resume:
	}
	return pub.Result{Status: pub.Unknown}
}

func TestAliasCrossZoneReservation(t *testing.T) {
	l := aliasLab(t)
	a := &aliasDelay{l.targets["public"], make(chan struct{}), make(chan struct{})}
	l.ad["public"] = a
	remote := &target{scope: "other", types: a.types, records: map[string][]pub.Member{}}
	l.ad["other"] = remote
	f := &l.cfg.Platform
	f.Targets["other"] = plan.Target{Type: "cloudflare", Zone: "example.net"}
	delete(f.Policies["alias"].Targets, "internal")
	f.Policies["other"] = plan.Policy{Mode: "auto", Targets: map[string]plan.Options{"other": {Record: &plan.Record{Mode: "cname", Source: "declaration"}}}}
	f.Bindings[1].AllowedPolicies = append(f.Bindings[1].AllowedPolicies, "other")
	l.configure()
	s := aliasDoc(t, 1, "")
	s.Ready[0].CNAME = "other.example.net"
	l.accept(s)
	done := make(chan error, 1)
	go func() { _, err := l.engine.Run(l.ctx, ""); done <- err }()
	select {
	case <-a.started:
	case <-time.After(3 * time.Second):
		t.Fatal("no dispatch")
	}
	s.Version++
	s.Ready = nil
	l.accept(s)
	rev := service(1)
	rev.Ready = []p.Declaration{{Ref: p.Ref{Object: "reverse", Host: "other.example.net"}, Policy: "other", CNAME: aliasHost}, {Ref: p.Ref{Object: "free", Host: "free.example.net"}, Policy: "other", CNAME: "else.example.org"}}
	l.accept(rev)
	l.run()
	if len(remote.records["other.example.net"]) != 0 || len(remote.records["free.example.net"]) != 1 {
		t.Fatal("unsafe concurrency")
	}
	close(a.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	l.restart()
	l.run()
	if len(remote.records["other.example.net"]) != 0 {
		t.Fatal("released on restart")
	}
	step := l.step("public", "CNAME")
	if step.Action != "resolve-unowned" {
		t.Fatal(step.Action, step.Reason)
	}
	if err := l.engine.ResolveUnowned(l.ctx, controller.Confirmation(step)); err != nil {
		t.Fatal(err)
	}
	l.run()
	if len(remote.records["other.example.net"]) != 1 {
		t.Fatal("reservation not released")
	}
}
func TestAliasRevokedPreflight(t *testing.T) {
	l := aliasLab(t)
	l.accept(service(1))
	l.accept(seaAddress(1, "192.0.2.1", 0))
	l.run()
	a := &preparedTarget{l.targets["edge"], make(chan struct{}), make(chan struct{})}
	l.ad["edge"] = a
	l.configure()
	l.accept(aliasDoc(t, 1, inheritFields))
	api := controller.API{Engine: l.engine, Wake: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- api.Reconcile(ctx, time.Hour, nil) }()
	select {
	case <-a.start:
	case <-time.After(3 * time.Second):
		t.Fatal("no preflight")
	}
	l.cfg.Platform.Bindings[2].AllowedBackends = nil
	l.configure()
	close(a.resume)
	api.Notify()
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	if a.writes != 1 || len(l.targets["public"].records[aliasHost]) != 0 {
		t.Fatal("dispatched after revocation")
	}
}

func TestAliasPendingImages(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		l := aliasLab(t)
		a := l.ad["internal"].(*markerTarget)
		s := aliasDoc(t, 1, "")
		l.accept(s)
		l.run()
		a.drop = true
		s.Version++
		if deleting {
			s.Ready = nil
		} else {
			s.Ready[0].CNAME = "next.example.com"
		}
		l.accept(s)
		l.run()
		s.Version++
		s.Ready = nil
		l.accept(s)
		rev := service(1)
		rev.Ready = []p.Declaration{{Ref: p.Ref{Host: host, Object: host}, Policy: "alias", CNAME: aliasHost}}
		if !deleting {
			rev.Ready = append(rev.Ready, p.Declaration{Ref: p.Ref{Host: "next.example.com", Object: "next"}, Policy: "alias", CNAME: aliasHost})
		}
		l.accept(rev)
		l.restart()
		a.drop = false
		l.run()
		for _, d := range rev.Ready {
			if len(a.records[d.Host]) > 0 {
				t.Fatal("lost pending image", d.Host)
			}
		}
		i := stateOf(t, l).Inventory["internal/"+aliasHost+"/CNAME/0"]
		if i.PendingWrite == nil {
			t.Fatal("missing pending mutation")
		}
		if deleting {
			delete(a.records, aliasHost)
			l.restart()
			l.run()
			if len(a.records[host]) != 0 {
				t.Fatal("released after transient absence")
			}
			confirmAliasDeletion(t, l, "internal")
		} else {
			a.records[aliasHost][0].Value = *i.PendingWrite.After
		}
		l.run()
		for _, d := range rev.Ready {
			if len(a.records[d.Host]) != 1 {
				t.Fatal("terminal readback did not release", d.Host)
			}
		}
	}
}

func TestAliasSeparateEntrance(t *testing.T) {
	l := aliasLab(t)
	f := &l.cfg.Platform
	f.Targets["other"] = plan.Target{Type: "caddy", Port: 9443}
	other := &target{scope: "other", types: []string{"SNI"}, records: map[string][]pub.Member{}}
	l.ad["other"] = other
	pol := f.Policies["inherit"]
	delete(pol.Targets, "edge")
	pol.Targets["other"] = plan.Options{}
	for _, id := range []string{"public", "internal"} {
		o := pol.Targets[id]
		o.DependsOn = "other"
		pol.Targets[id] = o
	}
	l.configure()
	l.accept(service(1))
	l.accept(seaAddress(1, "192.0.2.1", 0))
	l.accept(aliasDoc(t, 1, inheritFields))
	l.run()
	if other.writes > 0 || len(l.targets["public"].records[aliasHost]) > 0 {
		t.Fatal("borrowed route")
	}
	if l.engine.Transfer(l.ctx, "edge/"+aliasHost, "file", "nacos") == nil {
		t.Fatal("transferred without route")
	}
}

func TestAliasTransfer(t *testing.T) {
	l := aliasLab(t)
	b := l.cfg.Platform.Bindings[1]
	b.Source = "new"
	l.cfg.Platform.Bindings = append(l.cfg.Platform.Bindings, b)
	l.configure()
	l.accept(service(1))
	l.accept(seaAddress(1, "192.0.2.1", 0))
	l.accept(aliasDoc(t, 1, inheritFields))
	l.run()
	before := stateOf(t, l).Inventory["public/"+aliasHost+"/CNAME/0"].Refs[0].Version
	replacement := service(1)
	replacement.Source = "new"
	l.accept(replacement)
	if err := l.engine.Transfer(l.ctx, "edge/"+host, "file", "new"); err != nil {
		t.Fatal(err)
	}
	l.restart()
	l.run()
	if stateOf(t, l).Inventory["public/"+aliasHost+"/CNAME/0"].Refs[0].Version == before || l.targets["public"].writes != 2 || l.targets["edge"].writes != 2 {
		t.Fatal("transfer failed to refresh authorization or rewrote data")
	}
}

func TestAliasNoChaining(t *testing.T) {
	l := aliasLab(t)
	s := service(1)
	s.Ready[0].Policy = "alias"
	s.Ready[0].CNAME = "external.example.net"
	s.Ready[0].Backend = ""
	l.accept(s)
	l.accept(aliasDoc(t, 1, "requireBackend: true"))
	l.run()
	if len(l.targets["public"].records[aliasHost]) != 0 {
		t.Fatal("followed alias")
	}
}
