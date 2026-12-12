package integration

import (
	"context"
	"fmt"
	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
	"github.com/c1emon/portolan/internal/publisher/cloudflare"
	cf "github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/option"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

type reviewDNS struct {
	*markerTarget
	edge *target
}

func (a *reviewDNS) Prepare(ctx context.Context, ch pub.Change, _ bool) (func() pub.Result, pub.Result) {
	a.edge.pending = true
	return func() pub.Result { return a.Write(ctx, ch) }, pub.Result{}
}
func TestReplacementDependencyDuringPreflight(t *testing.T) {
	l, a := publishedAlias(t)
	l.ad["internal"] = &reviewDNS{a, l.targets["edge"]}
	l.policy(func(p *plan.Policy) { p.Targets["internal"] = plan.Options{DependsOn: "edge"} })
	l.run()
	if a.writes != 1 || len(a.records[host]) != 1 {
		t.Fatal("removed alias after replacement lost its entrance")
	}
}
func TestCloudflareListAfterIdentity(t *testing.T) {
	var lists, posts atomic.Int32
	var injected atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST":
			posts.Add(1)
			fmt.Fprint(w, `{"success":true,"result":{"id":"new"}}`)
		case r.URL.Path == "/zones/zone":
			if lists.Load() >= 2 {
				injected.Store(true)
			}
			fmt.Fprint(w, `{"success":true,"result":{"id":"zone","name":"example.com","account":{"id":"acct"}}}`)
		default:
			lists.Add(1)
			if injected.Load() {
				fmt.Fprint(w, `{"success":true,"result":[{"id":"manual","name":"blog.example.com","type":"CNAME","content":"manual.example.net","ttl":1}],"result_info":{"total_pages":1}}`)
			} else {
				fmt.Fprint(w, `{"success":true,"result":[],"result_info":{"total_pages":1}}`)
			}
		}
	}))
	defer srv.Close()
	l := setup(t)
	l.ad["public"] = &cloudflare.Adapter{Client: cf.NewClient(option.WithBaseURL(srv.URL), option.WithAPIToken("testing"), option.WithMaxRetries(0)), ZoneID: "zone", Zone: "example.com"}
	l.db.Close()
	l.dbpath = filepath.Join(t.TempDir(), "cf.db")
	l.open()
	l.policy(func(p *plan.Policy) { p.Targets = map[string]plan.Options{"public": {}} })
	l.accept(snap(1, route()))
	l.run()
	if !injected.Load() || posts.Load() != 0 {
		t.Fatal("stale Cloudflare POST", posts.Load())
	}
}

func TestWakeAddsTargetWhileReadBlocked(t *testing.T) {
	l, a := markerLab(t)
	started, resume := make(chan struct{}), make(chan struct{})
	b := &notifyingMarker{a, make(chan struct{}, 1)}
	l.ad["edge"] = &pausedTarget{l.targets["edge"], started, resume}
	l.ad["internal"] = b
	l.policy(edgeOnly)
	l.accept(snap(1, route()))
	api := &controller.API{Engine: l.engine, Wake: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(l.ctx)
	done := make(chan error, 1)
	go func() { done <- api.Reconcile(ctx, time.Hour, nil) }()
	defer func() { cancel(); close(resume); <-done }()
	<-started
	l.policy(func(p *plan.Policy) { p.Targets["internal"] = plan.Options{} })
	l.accept(snap(2, route()))
	api.Notify()
	select {
	case <-b.wrote:
	case <-time.After(3 * time.Second):
		t.Fatal("new DNS target blocked by unrelated read")
	}
}

type slowMarker struct {
	*markerTarget
	started, resume chan struct{}
}

func (a *slowMarker) Read(ctx context.Context, h string) (pub.View, error) {
	if a.started != nil {
		close(a.started)
		a.started = nil
		<-a.resume
	}
	return a.markerTarget.Read(ctx, h)
}

type announcedTarget struct {
	*target
	wrote chan struct{}
}

func (a *announcedTarget) Write(ctx context.Context, c pub.Change) pub.Result {
	r := a.target.Write(ctx, c)
	select {
	case a.wrote <- struct{}{}:
	default:
	}
	return r
}
func TestIndependentDependencyChain(t *testing.T) {
	l, a := markerLab(t)
	started, resume := make(chan struct{}), make(chan struct{})
	l.ad["internal"] = &slowMarker{a, started, resume}
	b := &announcedTarget{l.targets["public"], make(chan struct{}, 1)}
	l.ad["public"] = b
	l.configure()
	l.accept(snap(1, route()))
	done := make(chan error, 1)
	go func() { _, err := l.engine.Run(l.ctx, ""); done <- err }()
	<-started
	select {
	case <-b.wrote:
	case <-time.After(3 * time.Second):
		t.Error("independent dependency chain stalled")
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type reviewRetry struct {
	*markerTarget
	calls int
}

func (a *reviewRetry) Prepare(ctx context.Context, ch pub.Change, _ bool) (func() pub.Result, pub.Result) {
	a.calls++
	if a.calls == 1 {
		return nil, pub.Result{Status: pub.Rejected, Recovery: pub.Retry}
	}
	return func() pub.Result { return a.Write(ctx, ch) }, pub.Result{}
}
func TestTTLBackoffSharedByAllMembers(t *testing.T) {
	l, a := markerLab(t)
	d := route()
	d.Addresses = []string{"192.0.2.1", "192.0.2.2"}
	l.accept(snap(1, d))
	l.run()
	b := &reviewRetry{a, 0}
	l.ad["internal"] = b
	ttlPolicy(l, "auto", 120)
	l.run()
	l.run()
	if b.calls != 1 || a.writes != 2 {
		t.Fatal("second member bypassed group backoff", b.calls, a.writes)
	}
}

type reviewLate struct {
	*target
	entered, resume chan struct{}
}

func (a *reviewLate) Write(ctx context.Context, ch pub.Change) pub.Result {
	close(a.entered)
	<-a.resume
	return pub.Result{Status: pub.Rejected, Recovery: pub.Permission}
}
func TestLateDenialDoesNotBlockNewCredential(t *testing.T) {
	l := setup(t)
	a := &reviewLate{l.targets["edge"], make(chan struct{}), make(chan struct{})}
	l.ad["edge"] = a
	l.policy(edgeOnly)
	l.accept(snap(1, route()))
	done := make(chan error, 1)
	go func() { _, err := l.engine.Run(l.ctx, ""); done <- err }()
	<-a.entered
	l.ad["edge"] = a.target
	l.configure()
	close(a.resume)
	<-done
	l.run()
	if a.writes != 1 || l.step("edge", "SNI").Last.Recovery == pub.Permission {
		t.Fatal("new credential blocked")
	}
}
func TestReviewHoldsUnchangedInput(t *testing.T) {
	l := setup(t)
	l.policy(edgeOnly)
	l.accept(snap(1, route()))
	a := l.targets["edge"]
	a.fail = true
	for range 5 {
		l.run()
	}
	if a.writes != 1 {
		t.Fatalf("replayed review %d times", a.writes)
	}
	a.fail = false
	d := route()
	d.Addresses = []string{"192.0.2.42"}
	l.accept(snap(2, d))
	l.run()
	if a.writes != 2 {
		t.Fatal("new input not retried")
	}
}
