package integration

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
)

func TestExplicitRetirement(t *testing.T) {
	l := setup(t)
	l.accept(snap(1, route()))
	l.run()
	for _, raw := range []string{`{"mode":"auto"}`, `{"mode":"auto","targets":null}`, `{"mode":"auto","targets":{}}`} {
		var pol plan.Policy
		if err := json.Unmarshal([]byte(raw), &pol); err != nil {
			t.Fatal(err)
		}
		l.cfg.Platform.Policies["unused"] = pol
		if _, err := l.engine.StartTargets(l.ctx, l.cfg.Platform, l.ad); err == nil || !strings.Contains(err.Error(), "unused requires non-empty targets") {
			t.Fatal(err)
		}
		if err := l.engine.Configure(l.ctx, l.cfg.Platform, l.ad); err == nil {
			t.Fatal(raw)
		}
		l.run()
		if l.targets["edge"].writes != 1 || l.targets["public"].writes != 1 || l.targets["internal"].writes != 2 {
			t.Fatal("invalid reload wrote")
		}
	}
	delete(l.cfg.Platform.Policies, "unused")
	l.policy(func(p *plan.Policy) { delete(p.Targets, "public") })
	l.run()
	if len(l.targets["public"].records[host]) != 0 || len(l.targets["edge"].records[host]) != 1 {
		t.Fatal("partial removal")
	}
	l.policy(func(p *plan.Policy) { p.Retired = true; p.Targets = nil })
	l.run()
	for _, a := range l.targets {
		if len(a.records[host]) != 0 {
			t.Fatal(a.scope)
		}
	}
}

func setTokens(l *lab, api *controller.API, tokens map[string]string) {
	l.t.Helper()
	if _, err := api.Configure(l.ctx, l.cfg.Platform, l.ad, tokens, false); err != nil {
		l.t.Fatal(err)
	}
}
func TestWireContract(t *testing.T) {
	l := setup(t)
	api := &controller.API{Engine: l.engine}
	post := func(body string) int {
		req := httptest.NewRequest("POST", "/snapshot", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test")
		w := httptest.NewRecorder()
		api.ServeHTTP(w, req)
		return w.Code
	}
	for n := 1; n <= 3; n++ {
		if n > 1 {
			l.restart()
			api.Engine = l.engine
		}
		setTokens(l, api, map[string]string{"test": "sea"})
		s := snap(uint64(n), route())
		if n == 3 {
			s = snap(3)
		}
		raw, _ := json.Marshal(s)
		good := string(raw)
		for _, field := range []string{"Ready", "Waiting", "Backends"} {
			var fields map[string]json.RawMessage
			json.Unmarshal(raw, &fields)
			delete(fields, field)
			missing, _ := json.Marshal(fields)
			for _, bad := range []string{string(missing), strings.Replace(good, "{", `{"`+field+`":[],`, 1), strings.Replace(string(missing), "{", `{"`+field+`":null,`, 1), strings.Replace(string(missing), "{", `{"`+field+`":{},`, 1)} {
				if post(bad) != 400 {
					t.Fatal(field, n)
				}
			}
		}
		for _, bad := range []string{good + "{}", strings.Replace(good, `"Format":3`, `"Format":2`, 1), strings.Replace(good, "{", `{"extra":1,`, 1)} {
			if post(bad) != 400 {
				t.Fatal(n)
			}
		}
		if n < 3 {
			for _, field := range []string{`"Addresses":[],`, `"Port":0,`, `"addresses":null,`, `"Backend":"a","Backend":"b",`} {
				if post(strings.Replace(good, `"Ready":[{`, `"Ready":[{`+field, 1)) != 400 {
					t.Fatal(field)
				}
			}
		}
		if stateOf(t, l).Sources["sea"].Snapshot.Version != uint64(n-1) || post(good) != 204 || post(good) != 204 {
			t.Fatal(n)
		}
		l.run()
	}
	if len(l.targets["edge"].records[host]) != 0 {
		t.Fatal("explicit clear ignored")
	}
}

type pausedReader struct {
	*strings.Reader
	started, resume chan struct{}
}

func (p *pausedReader) Read(b []byte) (int, error) {
	if p.started != nil {
		close(p.started)
		p.started = nil
		<-p.resume
	}
	return p.Reader.Read(b)
}
func TestCredentialCommit(t *testing.T) {
	for _, id := range []string{"", "other", "sea", "invalid-candidate"} {
		t.Run(id, func(t *testing.T) {
			l := setup(t)
			a := &controller.API{Engine: l.engine}
			setTokens(l, a, map[string]string{"old": "sea"})
			raw, _ := json.Marshal(snap(1, route()))
			started, resume := make(chan struct{}), make(chan struct{})
			req := httptest.NewRequest("POST", "/snapshot", &pausedReader{strings.NewReader(string(raw)), started, resume})
			req.Header.Set("Authorization", "Bearer old")
			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() { defer close(done); a.ServeHTTP(w, req) }()
			<-started
			tokens := map[string]string{"new": "sea"}
			if id != "" {
				tokens["old"] = id
			}
			if id == "invalid-candidate" {
				l.targets["edge"].scope = "changed"
			}
			_, err := a.Configure(l.ctx, l.cfg.Platform, l.ad, tokens, false)
			close(resume)
			<-done
			ok := id == "sea" || id == "invalid-candidate"
			if (err != nil) != (id == "invalid-candidate") || (w.Code == 204) != ok || (len(stateOf(t, l).Sources) > 0) != ok {
				t.Fatal(err, w.Code)
			}
			req = httptest.NewRequest("POST", "/snapshot", strings.NewReader(string(raw)))
			req.Header.Set("Authorization", "Bearer new")
			w = httptest.NewRecorder()
			a.ServeHTTP(w, req)
			if (w.Code == 204) != (err == nil) {
				t.Fatal(w.Code)
			}
		})
	}
}
func TestIncompatibleState(t *testing.T) {
	l := setup(t)
	old := stateOf(t, l)
	old.Format = 0
	old.Sources["sea"] = controller.Source{}
	if err := l.db.Save("controller", old); err != nil {
		t.Fatal(err)
	}
	if _, err := controller.Open(l.db); err == nil {
		t.Fatal("accepted obsolete state")
	}
}

type pausedTarget struct {
	*target
	started, resume chan struct{}
}

func (a *pausedTarget) Read(ctx context.Context, h string) (pub.View, error) {
	if a.started != nil {
		close(a.started)
		a.started = nil
		<-a.resume
	}
	return a.target.Read(ctx, h)
}
func TestAdminRotationDuringObservation(t *testing.T) {
	for _, keep := range []bool{true, false} {
		l := setup(t)
		l.policy(func(p *plan.Policy) { p.Mode = "manual" })
		l.accept(snap(1, route()))
		token := controller.Confirmation(l.step("edge", "SNI"))
		a := &controller.API{Engine: l.engine}
		started, resume := make(chan struct{}), make(chan struct{})
		l.ad["edge"] = &pausedTarget{l.targets["edge"], started, resume}
		setTokens(l, a, map[string]string{"old": "@admin"})
		req := httptest.NewRequest("POST", "/apply", strings.NewReader(`{"Confirmation":"`+token+`"}`))
		req.Header.Set("Authorization", "Bearer old")
		w := httptest.NewRecorder()
		done := make(chan struct{})
		go func() { defer close(done); a.ServeHTTP(w, req) }()
		<-started
		tokens := map[string]string{"new": "@admin", "old": "sea"}
		if keep {
			tokens["old"] = "@admin"
		}
		setTokens(l, a, tokens)
		close(resume)
		<-done
		if (w.Code == 200) != keep || (l.targets["edge"].writes == 1) != keep {
			t.Fatal(w.Code, keep)
		}
	}
}

func TestDurableAuthorization(t *testing.T) {
	for _, remove := range []bool{false, true} {
		l := setup(t)
		d := route()
		l.accept(snap(1, d))
		l.run()
		review := l.cfg.Platform.Policies["sea-edge"]
		review.Mode = "manual"
		if remove {
			review.Targets = map[string]plan.Options{"edge": {}}
		}
		l.cfg.Platform.Policies["review"] = review
		l.cfg.Platform.Bindings[0].AllowedPolicies = []string{"review", "sea-edge"}
		l.configure()
		d.Policy = "review"
		d.Addresses = []string{"192.0.2.23"}
		l.accept(snap(2, d))
		d.Policy = "forbidden"
		bad := snap(3, d)
		bad.Backends = nil
		l.accept(bad)
		l.accept(snap(4))
		l.restart()
		before := stateOf(t, l)
		r := l.engine.Plan(l.ctx)
		if !reflect.DeepEqual(before, stateOf(t, l)) || len(r.Steps) != 4 {
			t.Fatal("read-only plan changed state")
		}
		for _, s := range l.run().Steps {
			if s.Mode != "manual" || s.Action != "delete" {
				t.Fatal(s.Key(), s.Mode, s.Action)
			}
		}
		for id, a := range l.targets {
			if a.writes != len(a.records[host]) || len(a.records[host]) == 0 {
				t.Fatal(id, a.writes)
			}
		}
	}
}
func TestSaveFailureBlocksWrites(t *testing.T) {
	l := setup(t)
	l.accept(snap(1, route()))
	l.db.Close()
	if l.engine.Accept("sea", snap(2)) == nil {
		t.Fatal("confirmed failed save")
	}
	if _, err := l.engine.Run(l.ctx, ""); err == nil {
		t.Fatal("storage error suppressed")
	}
	for _, a := range l.targets {
		if a.writes != 0 {
			t.Fatal("write despite storage error")
		}
	}
}
func TestOrdinaryOwnerLifecycle(t *testing.T) {
	l := setup(t)
	l.bind("other", "gateway/public", "sea-edge")
	d := route()
	l.accept(snap(1, d))
	l.run()
	other := snap(1, d)
	other.Source = "other"
	l.accept(other)
	l.accept(snap(2))
	l.restart()
	l.run()
	if stateOf(t, l).Owners["edge/"+host] != "sea" || l.step("edge", "SNI").Action != "conflict" || l.targets["edge"].writes != 1 {
		t.Fatal("implicit takeover")
	}
	other = snap(2)
	other.Source = "other"
	l.accept(other)
	l.run()
	if len(stateOf(t, l).Owners) != 0 {
		t.Fatal("ordinary owner not released")
	}
	other = snap(3, d)
	other.Source = "other"
	l.accept(other)
	l.run()
	if stateOf(t, l).Owners["edge/"+host] != "other" {
		t.Fatal("reuse blocked")
	}
}

func TestResolveUnowned(t *testing.T) {
	for _, missing := range []bool{false, true} {
		l := setup(t)
		l.policy(func(p *plan.Policy) { p.Targets = map[string]plan.Options{"edge": {}} })
		a := l.targets["edge"]
		a.unknown = true
		a.loseProof = true
		l.accept(snap(1, route()))
		l.run()
		if missing {
			delete(a.records, host)
		}
		l.accept(snap(2))
		l.restart()
		l.run()
		s := l.step("edge", "SNI")
		if s.Action != "resolve-unowned" || s.Attempt == "" {
			t.Fatal(s.Action)
		}
		token := controller.Confirmation(s)
		api := &controller.API{Engine: l.engine}
		setTokens(l, api, map[string]string{"source": "sea", "admin": "@admin"})
		call := func(who string) int {
			req := httptest.NewRequest("POST", "/resolve-unowned", strings.NewReader(`{"Confirmation":"`+token+`"}`))
			req.Header.Set("Authorization", "Bearer "+who)
			w := httptest.NewRecorder()
			api.ServeHTTP(w, req)
			return w.Code
		}
		if call("source") != 403 {
			t.Fatal("source resolved")
		}
		a.scope = "other"
		if call("admin") < 400 {
			t.Fatal("changed scope")
		}
		a.scope = "edge"
		a.pending = true
		if call("admin") < 400 {
			t.Fatal("pending observation")
		}
		a.pending = false
		original := a.records[host]
		a.records[host] = []pub.Member{{ID: "other", Value: pub.Value{Type: "SNI", Data: "different"}}}
		if call("admin") < 400 {
			t.Fatal("stale observation")
		}
		a.records[host] = original
		if call("admin") >= 300 || call("admin") < 400 || a.writes != 1 {
			t.Fatal("resolution did not finish once")
		}
		l.restart()
		state := stateOf(t, l)
		if len(state.Owners) != 0 || len(state.Inventory) != 0 || state.Resolutions[s.Attempt] != s.Key() {
			t.Fatal("resolution not durable")
		}
	}
}
func TestFreshStoreForeignMarker(t *testing.T) {
	l, a := markerLab(t)
	d := route()
	d.Addresses = []string{"192.0.2.1"}
	m := manualA(d.Addresses[0])
	m.ID = "foreign"
	m.Proof = m.ID
	a.records[host] = []pub.Member{m}
	l.accept(snap(1, d))
	l.run()
	s := l.step("internal", "A")
	if s.Action != "conflict" || l.engine.Adopt(l.ctx, controller.Confirmation(s)) == nil || l.engine.ResolveUnowned(l.ctx, controller.Confirmation(s)) == nil || a.writes != 0 {
		t.Fatal("unrecognized proof accepted")
	}
}

func TestConfirmationLifecycle(t *testing.T) {
	l := setup(t)
	independent(l)
	l.policy(func(p *plan.Policy) { p.Mode = "manual" })
	file := p.Snapshot{Format: p.IndependentFormat, Source: "file", Version: 1, Synced: true, Ready: []p.Declaration{{Ref: p.Ref{Object: host, Host: host}}}, Backends: []p.Backend{{Name: "service", Object: "service", Addresses: []string{"192.0.2.1"}}}}
	l.accept(file)
	first := l.engine.Plan(l.ctx)
	token := controller.Confirmation(l.step("edge", "SNI"))
	if !reflect.DeepEqual(first, l.engine.Plan(l.ctx)) {
		t.Fatal("unstable plan")
	}
	l.accept(file)
	d := route()
	d.Addresses = []string{"192.0.2.1"}
	sea := snap(1, d)
	sea.Ready = nil
	l.accept(sea)
	l.restart()
	if token != controller.Confirmation(l.step("edge", "SNI")) {
		t.Fatal("unrelated change expired confirmation")
	}
	for _, backend := range []string{"vip", ""} {
		file.Version++
		file.Ready[0].Backend = backend
		l.accept(file)
	}
	l.restart()
	if _, err := l.engine.Run(l.ctx, token); err == nil {
		t.Fatal("ABA replay")
	}
	token = controller.Confirmation(l.step("edge", "SNI"))
	saved := file.Ready
	file.Version++
	file.Ready = nil
	l.accept(file)
	file.Version++
	file.Ready = saved
	l.accept(file)
	if _, err := l.engine.Run(l.ctx, token); err == nil || l.targets["edge"].writes != 0 {
		t.Fatal("withdrawal replay")
	}
}
func TestCloudflareReplacement(t *testing.T) {
	for _, replacement := range []string{"192.0.2.3", "2001:db8::3"} {
		l := setup(t)
		cf := l.targets["public"]
		address := func(ips ...string) {
			l.policy(func(p *plan.Policy) {
				p.Targets["public"] = plan.Options{Record: &plan.Record{Mode: "address", Source: "platform", Addresses: ips}}
			})
		}
		address("192.0.2.1")
		l.accept(snap(1, route()))
		l.run()
		old := cf.records[host][0]
		hand := old
		hand.ID = "hand"
		hand.Proof = ""
		hand.Data = "192.0.2.2"
		cf.records[host] = append(cf.records[host], hand)
		address(replacement)
		cf.fail = true
		l.run()
		if !slices.Equal(cf.records[host], []pub.Member{old, hand}) || cf.writes != 2 {
			t.Fatal("unsafe replacement", cf.writes)
		}
		l.restart()
		cf.fail = false
		l.run()
		if len(cf.records[host]) != 2 || cf.records[host][0] != hand || cf.records[host][1].Data != replacement || cf.writes != 4 {
			t.Fatal("lost manual record", cf.records[host], cf.writes)
		}
		address(hand.Data)
		l.run()
		if cf.writes != 4 || l.step("public", "A").Action != "adopt" {
			t.Fatal("implicit adoption")
		}
	}
}

func TestExclusiveMigrationChecksEachDelete(t *testing.T) {
	for _, alias := range []bool{false, true} {
		l := setup(t)
		cf := l.targets["public"]
		change := func(cname bool) {
			l.policy(func(p *plan.Policy) {
				o := plan.Options{DependsOn: "edge"}
				if !cname {
					o.Record = &plan.Record{Mode: "address", Source: "platform", Addresses: []string{"192.0.2.1", "2001:db8::1"}}
				}
				p.Targets["public"] = o
			})
		}
		change(alias)
		l.accept(snap(1, route()))
		l.run()
		before := cf.writes
		change(!alias)
		edge := l.targets["edge"]
		edge.pending = true
		l.run()
		if cf.writes != before {
			t.Fatal("deleted without verified entrance")
		}
		edge.pending = false
		l.policy(func(p *plan.Policy) { p.Mode = "manual" })
		if !alias {
			s := l.step("public", "A")
			if _, err := l.engine.Run(l.ctx, controller.Confirmation(s)); err != nil {
				t.Fatal(err)
			}
			if len(cf.records[host]) != 1 {
				t.Fatal("approved multiple deletes")
			}
			second := controller.Confirmation(l.step("public", "AAAA"))
			edge.pending = true
			if _, err := l.engine.Run(l.ctx, second); err == nil || cf.writes != before+1 {
				t.Fatal("continued after lost entrance")
			}
			edge.pending = false
			cf.records[host] = append(cf.records[host], manualA("192.0.2.99"))
			if _, err := l.engine.Run(l.ctx, second); err == nil || cf.writes != before+1 {
				t.Fatal("continued across unmanaged conflict")
			}
		}
	}
}

func TestFirstClaimAndSharedRelease(t *testing.T) {
	for _, scenario := range []string{"competing", "rejected", "pending", "shared"} {
		t.Run(scenario, func(t *testing.T) {
			l := setup(t)
			d := route()
			l.policy(func(p *plan.Policy) { p.Targets = map[string]plan.Options{"edge": {}} })
			other := d
			if scenario == "shared" {
				other.Gateway = "gw/other"
			}
			l.bind("other", other.Gateway, "sea-edge")
			second := snap(1, other)
			second.Source = "other"
			edge := l.targets["edge"]
			edge.fail = scenario == "rejected"
			edge.unknown = scenario == "pending"
			edge.loseProof = edge.unknown
			l.accept(snap(1, d))
			if scenario != "competing" {
				l.run()
			}
			l.accept(second)
			l.run()
			entry := "edge/" + host
			switch scenario {
			case "competing":
				if edge.writes != 0 || len(stateOf(t, l).Owners) != 0 {
					t.Fatal("first claimant won by ordering")
				}
			case "rejected":
				if len(stateOf(t, l).Owners) != 0 {
					t.Fatal("rejection retained reservation")
				}
				edge.fail = false
				l.accept(snap(2))
				l.run()
				if stateOf(t, l).Owners[entry] != "other" || edge.writes != 2 {
					t.Fatal("rejection blocked reuse")
				}
			case "pending":
				l.accept(snap(2))
				l.restart()
				l.run()
				if !stateOf(t, l).Provisional[entry] || edge.writes != 1 || l.engine.Transfer(l.ctx, entry, "sea", "other") == nil {
					t.Fatal("unproven owner displaced")
				}
			case "shared":
				l.accept(snap(2))
				l.run()
				l.restart()
				owners := stateOf(t, l).Owners
				if owners[entry] != "" || owners["other/"+host] != "other" || len(edge.records[host]) != 1 || edge.writes != 1 {
					t.Fatal("shared object lost or reservation retained")
				}
			}
		})
	}
}
