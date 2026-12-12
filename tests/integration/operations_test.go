package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
	"github.com/c1emon/portolan/internal/publisher/caddy"
	"github.com/c1emon/portolan/internal/publisher/cloudflare"
	"github.com/c1emon/portolan/internal/publisher/rfc2136"
	cf "github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/option"
)

type counted struct {
	*target
	scopes, reads int
}

func (a *counted) Scope(ctx context.Context) (string, error) { a.scopes++; return a.target.Scope(ctx) }
func (a *counted) Read(ctx context.Context, h string) (pub.View, error) {
	a.reads++
	return a.target.Read(ctx, h)
}
func batch(l *lab, n int) {
	l.policy(func(p *plan.Policy) { p.Targets = map[string]plan.Options{"edge": {}} })
	ds := make([]p.Declaration, n)
	for i := range ds {
		ds[i] = route()
		ds[i].Host = fmt.Sprintf("site%d.example.com", i)
	}
	l.accept(snap(1, ds...))
}
func TestBatchCounts(t *testing.T) {
	for _, n := range []int{10, 20} {
		l := setup(t)
		a := &counted{target: l.targets["edge"]}
		l.ad["edge"] = a
		batch(l, n)
		for pass := 0; pass < 2; pass++ {
			a.scopes, a.reads = 0, 0
			before := a.writes
			l.run()
			t.Log(n, pass, a.scopes, a.reads, a.writes-before)
			if a.writes != n || a.scopes > 3*n+1 || a.reads > 3*n+1 {
				t.Fatal(a.writes)
			}
		}
	}
}

func TestCaddyBatch(t *testing.T) {
	for _, n := range []int{10, 20, 1} {
		l := setup(t)
		active := new(activeServer)
		var gets, patches atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" {
				gets.Add(1)
			} else if patches.Add(1) == 1 && n == 1 {
				active.Lock()
				active.version++
				active.routes = []json.RawMessage{json.RawMessage(`{"handle":[{"handler":"close"}]}`)}
				active.Unlock()
			}
			active.ServeHTTP(w, r)
		}))
		defer srv.Close()
		l.ad["edge"] = &caddy.Adapter{URL: srv.URL, Server: "edge", Identity: "edge-device", Listen: ":443", Client: srv.Client(), Insert: -1}
		l.db.Close()
		l.dbpath = filepath.Join(t.TempDir(), "batch.db")
		l.open()
		batch(l, n)
		gets.Store(0)
		r := l.run()
		if n == 1 {
			if patches.Load() != 1 || len(r.Steps) != 1 || r.Steps[0].Action != "conflict" {
				t.Fatal(r.Steps)
			}
			continue
		}
		if patches.Load() != int32(n) || int(gets.Load()) > 3*n+1 {
			t.Fatal(n, gets.Load(), patches.Load())
		}
		t.Log(n, gets.Swap(0), patches.Load())
		l.run()
		if gets.Load() > 2 || patches.Load() != int32(n) {
			t.Fatal(gets.Load(), patches.Load())
		}
	}
}

type notifyingMarker struct {
	*markerTarget
	wrote chan struct{}
}

func (a *notifyingMarker) Write(ctx context.Context, ch pub.Change) pub.Result {
	r := a.markerTarget.Write(ctx, ch)
	select {
	case a.wrote <- struct{}{}:
	default:
	}
	return r
}
func TestIndependentProgress(t *testing.T) {
	l, a := markerLab(t)
	started, resume := make(chan struct{}), make(chan struct{})
	b := &notifyingMarker{a, make(chan struct{}, 1)}
	l.ad["edge"] = &pausedTarget{l.targets["edge"], started, resume}
	l.ad["internal"] = b
	api := &controller.API{Engine: l.engine}
	setTokens(l, api, map[string]string{"admin-secret": "@admin"})
	l.accept(snap(1, route()))
	done := make(chan error, 1)
	go func() { _, err := l.engine.Run(l.ctx, ""); done <- err }()
	<-started
	queryStatus(t, api, "/targets", "admin-secret", 200)
	select {
	case <-b.wrote:
	case <-time.After(3 * time.Second):
		close(resume)
		t.Fatal("independent write blocked")
	}
	l.accept(snap(2))
	close(resume)
	if err := <-done; err != nil || l.targets["edge"].writes != 0 {
		t.Fatal(err)
	}
}

type barrier struct {
	pub.Adapter
	entered, resume chan struct{}
	sent            atomic.Int32
}

func (a *barrier) Adopt(context.Context, pub.Change) pub.Result { panic("unexpected adopt") }
func (a *barrier) Prepare(ctx context.Context, ch pub.Change, _ bool) (func() pub.Result, pub.Result) {
	send, result := a.Adapter.(pub.Preparer).Prepare(ctx, ch, false)
	if send == nil {
		return nil, result
	}
	close(a.entered)
	<-a.resume
	return func() pub.Result { a.sent.Add(1); return send() }, pub.Result{}
}
func wireTarget(t *testing.T, l *lab, id string) pub.Adapter {
	if id == "internal" {
		target := l.cfg.Platform.Targets[id]
		target.Zone = "apps.example.com"
		l.cfg.Platform.Targets[id] = target
		key, secret := "test.apps.example.com.", fixtureKey("local")
		addr := signedExampleZone(t, "local", key, secret)
		a, err := rfc2136.New(addr, target.Zone, key, "local", secret)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	active := new(activeServer)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("unexpected HTTP mutation")
			w.WriteHeader(409)
			return
		}
		if id == "edge" {
			active.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/dns_records") {
			fmt.Fprint(w, `{"success":true,"result":[],"result_info":{"total_pages":1}}`)
			return
		}
		fmt.Fprint(w, `{"success":true,"result":{"id":"zone","name":"example.com","account":{"id":"account"}}}`)
	}))
	t.Cleanup(srv.Close)
	if id == "edge" {
		return &caddy.Adapter{URL: srv.URL, Server: "edge", Identity: "edge-device", Listen: ":443", Client: srv.Client()}
	}
	return &cloudflare.Adapter{Client: cf.NewClient(option.WithBaseURL(srv.URL), option.WithAPIToken("testing"), option.WithMaxRetries(0)), ZoneID: "zone", Zone: "example.com"}
}
func TestFinalPreflight(t *testing.T) {
	for _, id := range []string{"edge", "public", "internal"} {
		for _, event := range []string{"withdraw", "manual", "cancel", "transfer"} {
			t.Run(id+"/"+event, func(t *testing.T) {
				l := setup(t)
				a := &barrier{Adapter: wireTarget(t, l, id), entered: make(chan struct{}), resume: make(chan struct{})}
				l.ad[id] = a
				l.db.Close()
				l.dbpath = filepath.Join(t.TempDir(), "wire.db")
				l.open()
				l.policy(func(p *plan.Policy) { p.Targets = map[string]plan.Options{id: {}} })
				d := route()
				d.Host = "blog.apps.example.com"
				d.Addresses = d.Addresses[:1]
				l.accept(snap(1, d))
				ctx, cancel := context.WithCancel(l.ctx)
				defer cancel()
				done := make(chan error, 1)
				go func() { _, err := l.engine.Run(ctx, ""); done <- err }()
				select {
				case <-a.entered:
				case err := <-done:
					t.Fatalf("missing preflight %v", err)
				}
				switch event {
				case "withdraw":
					l.accept(snap(2))
				case "manual":
					l.policy(func(p *plan.Policy) { p.Mode = "manual" })
				case "cancel":
					cancel()
				case "transfer":
					l.bind("other", d.Gateway, "sea-edge")
					s := snap(1, d)
					s.Source = "other"
					l.accept(s)
					if err := l.engine.Transfer(ctx, "edge/"+d.Host, "sea", "other"); err != nil {
						t.Fatal(err)
					}
				}
				close(a.resume)
				<-done
				if a.sent.Load() != 0 || len(stateOf(t, l).Inventory) != 0 {
					t.Fatal("stale write")
				}
			})
		}
	}
}

type lateTarget struct {
	*target
	entered, resume chan struct{}
}

func (a *lateTarget) Write(ctx context.Context, ch pub.Change) pub.Result {
	close(a.entered)
	<-a.resume
	return a.target.Write(ctx, ch)
}
func TestLateReceipt(t *testing.T) {
	for _, transfer := range []bool{false, true} {
		l := setup(t)
		a := &lateTarget{l.targets["edge"], make(chan struct{}), make(chan struct{})}
		l.ad["edge"] = a
		l.policy(edgeOnly)
		d := route()
		if transfer {
			l.ad["edge"] = a.target
			l.configure()
			l.accept(snap(1, d))
			l.run()
			l.ad["edge"] = a
			l.configure()
			d.Addresses = []string{"192.0.2.55"}
		}
		l.accept(snap(2, d))
		ctx, cancel := context.WithCancel(l.ctx)
		done := make(chan error, 1)
		go func() { _, err := l.engine.Run(ctx, ""); done <- err }()
		<-a.entered
		l.run()
		if transfer {
			l.bind("other", d.Gateway, "sea-edge")
			s := snap(1, d)
			s.Source = "other"
			l.accept(s)
			if err := l.engine.Transfer(ctx, "edge/"+host, "sea", "other"); err != nil {
				t.Fatal(err)
			}
		}
		l.accept(snap(3))
		cancel()
		close(a.resume)
		<-done
		state := stateOf(t, l)
		if state.Sources["sea"].Snapshot.Version != 3 || a.writes != map[bool]int{true: 2, false: 1}[transfer] || len(state.Inventory) != 1 {
			t.Fatal("late receipt lost newer state")
		}
		for _, i := range state.Inventory {
			if transfer && i.Refs[0].Source != "other" {
				t.Fatal("transfer undone")
			}
		}
		l.ad["edge"] = a.target
		l.restart()
		l.run()
		if a.writes != 2 {
			t.Fatal(a.writes)
		}
	}
}

type deniedTarget struct {
	*target
	denied bool
	reads  int
}

func (a *deniedTarget) Read(ctx context.Context, h string) (pub.View, error) {
	a.reads++
	return a.target.Read(ctx, h)
}
func (a *deniedTarget) Write(ctx context.Context, ch pub.Change) pub.Result {
	if a.denied {
		a.writes++
		return pub.Result{Status: pub.Rejected, Recovery: pub.Permission, Reason: "sensitive denial"}
	}
	return a.target.Write(ctx, ch)
}
func TestPermissionRetry(t *testing.T) {
	l := setup(t)
	a := &deniedTarget{target: l.targets["edge"], denied: true}
	l.ad["edge"] = a
	l.policy(edgeOnly)
	l.accept(snap(1, route()))
	old := controller.Confirmation(l.step("edge", "SNI"))
	l.run()
	a.denied = false
	before := a.reads
	l.run()
	if a.reads != before {
		t.Fatal("permission wait probed too frequently")
	}
	l.restart()
	l.run()
	s := l.step("edge", "SNI")
	fresh := controller.Confirmation(s)
	if a.writes != 1 || old == fresh || s.Last.Recovery != pub.Permission {
		t.Fatal("permission wait lost")
	}
	if _, err := l.engine.Run(l.ctx, old); err == nil {
		t.Fatal("old confirmation accepted")
	}
	if _, err := l.engine.Run(l.ctx, fresh); err != nil || a.writes != 2 {
		t.Fatal(err)
	}
}

type unstable struct {
	*target
	calls int
}

func (a *unstable) Scope(context.Context) (string, error) {
	a.calls++
	return "", fmt.Errorf("offline")
}
func TestRepeatedCandidate(t *testing.T) {
	l := setup(t)
	old := l.ad["edge"]
	a := &unstable{target: l.targets["edge"]}
	l.ad["edge"] = a
	for range 4 {
		if err := l.engine.Configure(l.ctx, l.cfg.Platform, l.ad); err == nil {
			t.Fatal("offline accepted")
		}
		l.accept(snap(1, route()))
		l.run()
	}
	if a.calls != 1 || a.writes != 1 {
		t.Fatal(a.calls, a.writes)
	}
	l.ad["edge"] = old
	l.configure()
}
