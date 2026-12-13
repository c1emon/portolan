package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/config"
	p "github.com/c1emon/portolan/internal/publication"
	"github.com/c1emon/portolan/internal/source/docker"
	"github.com/c1emon/portolan/internal/store"
)

func TestDockerHandoff(t *testing.T) {
	for _, scenario := range []string{"superseded", "busy", "rejected"} {
		t.Run(scenario, func(t *testing.T) { testDockerHandoff(t, scenario) })
	}
}

func testDockerHandoff(t *testing.T, scenario string) {
	reject := scenario == "rejected"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	type proxy struct {
		endpoint   string
		scan       chan chan string
		wake       chan struct{}
		notifyInfo atomic.Pointer[chan struct{}]
	}
	newProxy := func() *proxy {
		x := &proxy{scan: make(chan chan string), wake: make(chan struct{}, 1)}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			if q.Header.Get("Authorization") != "" {
				t.Error("controller token leaked")
			}
			switch q.URL.Path {
			case "/v1.44/info":
				w.Write([]byte(`{"ID":"engine"}`))
				if notify := x.notifyInfo.Swap(nil); notify != nil {
					close(*notify)
				}
			case "/v1.44/events":
				for {
					select {
					case <-q.Context().Done():
						return
					case <-x.wake:
						w.Write([]byte("{}\n"))
						w.(http.Flusher).Flush()
					}
				}
			case "/v1.44/containers/json":
				reply := make(chan string, 1)
				select {
				case x.scan <- reply:
				case <-q.Context().Done():
					return
				}
				select {
				case h := <-reply:
					switch h {
					case "failed":
						w.WriteHeader(503)
						return
					case "missing":
						w.Write([]byte("[]"))
						return
					}
					json.NewEncoder(w).Encode([]docker.Container{{ID: "c", Names: []string{"/web"}, Labels: map[string]string{"portolan.enable": "true", "portolan.hostnames": h}}})
				case <-q.Context().Done():
				}
			default:
				t.Error("unexpected request")
			}
		}))
		t.Cleanup(server.Close)
		x.endpoint = "tcp" + strings.TrimPrefix(server.URL, "http")
		return x
	}
	broken, old, next := newProxy(), newProxy(), newProxy()
	reports := make(chan p.Snapshot, 10)
	ctl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		var s p.Snapshot
		if e := json.NewDecoder(q.Body).Decode(&s); e != nil {
			t.Error("invalid snapshot")
			return
		}
		reports <- s
		if reject {
			if q.Header.Get("Authorization") == "Bearer next" {
				w.WriteHeader(403)
			} else {
				w.WriteHeader(204)
			}
			return
		}
		if len(s.Ready) != 1 {
			t.Error("expected one ready declaration")
			return
		}
		if strings.HasPrefix(s.Ready[0].Host, "new") {
			if q.Header.Get("Authorization") != "Bearer next" {
				t.Error("wrong candidate credentials")
			}
			w.WriteHeader(502)
			return
		}
		if q.Header.Get("Authorization") != "Bearer old" {
			t.Error("wrong credentials")
		}
		w.WriteHeader(204)
	}))
	t.Cleanup(ctl.Close)
	t.Setenv("PORTOLAN_OLD", "old")
	t.Setenv("PORTOLAN_NEXT", "next")
	a := config.Agent{Database: filepath.Join(t.TempDir(), "a.db"), Controller: ctl.URL, Source: "docker", Provider: "docker", CredentialRef: "PORTOLAN_OLD", Docker: &config.Docker{Endpoint: old.endpoint}}
	if reject {
		a.Docker.Removal.GracePeriod = "1ns"
	}
	b := a
	b.Docker = &config.Docker{Endpoint: next.endpoint}
	b.CredentialRef = "PORTOLAN_NEXT"
	db, e := store.Open(a.Database)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	mixed := a
	mixed.Provider = "file"
	mixed.Path = "x"
	if _, err := prepareAgent(mixed, db); err == nil {
		t.Fatal("mixed provider")
	}
	var cfg atomic.Pointer[config.Agent]
	initial := a
	initial.Docker = &config.Docker{Endpoint: broken.endpoint}
	cfg.Store(&initial)
	reverted := make(chan struct{}, 1)
	var reverting atomic.Bool
	ticks := make(chan time.Time, 2)
	done := make(chan error, 1)
	go func() {
		done <- superviseAgent(ctx, initial, func() (config.Agent, error) {
			current := *cfg.Load()
			if reverting.Swap(false) {
				reverted <- struct{}{}
			}
			return current, nil
		}, ticks, func(c config.Agent) (agentSource, error) { return prepareAgent(c, db) })
	}()
	defer func() { cancel(); <-done }()
	scan := func(x *proxy) chan string {
		t.Helper()
		select {
		case reply := <-x.scan:
			return reply
		case <-ctx.Done():
			t.Fatal("scan timeout")
			return nil
		}
	}
	expect := func(v uint64, h string) {
		t.Helper()
		select {
		case s := <-reports:
			if s.Version != v || len(s.Ready) != 1 || s.Ready[0].Host != h {
				t.Fatal("unexpected report", s.Version, len(s.Ready))
			}
		case <-ctx.Done():
			t.Fatal("missing report")
		}
	}
	scan(broken)
	cfg.Store(&a)
	ticks <- time.Now()
	scan(old) <- "old.test"
	expect(1, "old.test")
	if reject {
		old.wake <- struct{}{}
		scan(old) <- "missing"
		waiting := func() {
			t.Helper()
			select {
			case s := <-reports:
				if len(s.Waiting) != 1 {
					t.Fatal("grace elapsed across a failed scan")
				}
			case <-ctx.Done():
				t.Fatal("missing waiting snapshot")
			}
		}
		waiting()
		cfg.Store(&b)
		ticks <- time.Now()
		candidate := scan(next)
		old.wake <- struct{}{}
		failed := scan(old)
		candidate <- "new.test"
		expect(3, "new.test")
		failed <- "failed"
		old.wake <- struct{}{}
		scan(old) <- "missing"
		waiting()
		return
	}
	cfg.Store(&b)
	ticks <- time.Now()
	canceled := scan(next)
	// An unchanged active report cannot invalidate an in-flight candidate.
	old.wake <- struct{}{}
	scan(old) <- "old.test"
	expect(1, "old.test")
	cfg.Store(&a)
	reverting.Store(true)
	canceled <- "canceled.test"
	select {
	case <-reverted:
	case <-next.scan:
		t.Fatal("unchanged report invalidated candidate")
	case <-ctx.Done():
		t.Fatal("candidate never rechecked")
	}
	old.wake <- struct{}{}
	scan(old) <- "old.test"
	expect(1, "old.test")
	cfg.Store(&b)
	ticks <- time.Now()
	stale := scan(next)
	old.wake <- struct{}{}
	scan(old) <- "changed.test"
	expect(2, "changed.test")
	stale <- "stale.test"
	fresh := scan(next)
	// The next candidate scan must get a chance even if the active
	// watcher keeps completing scans while it is in flight.
	old.wake <- struct{}{}
	late := scan(old)
	if scenario == "busy" {
		checked := make(chan struct{})
		old.notifyInfo.Store(&checked)
		late <- "busy.test"
		select {
		case <-checked:
		case <-ctx.Done():
			t.Fatal("active scan did not reach final identity check")
		}
	}
	fresh <- "new.test"
	expect(3, "new.test")
	if scenario != "busy" {
		late <- "late.test"
	}
	next.wake <- struct{}{}
	scan(next) <- "new.test"
	expect(3, "new.test")
}
