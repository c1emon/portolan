package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/config"
	p "github.com/c1emon/portolan/internal/publication"
	"github.com/c1emon/portolan/internal/store"
)

type pollLog chan string

func (l pollLog) Write(b []byte) (int, error) { l <- string(b); return len(b), nil }

func (l pollLog) expect(t *testing.T, fields ...string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case line := <-l:
			for _, secret := range []string{"secret-fixture", "private-doc.example"} {
				if strings.Contains(line, secret) {
					t.Fatal("log disclosed protected data")
				}
			}
			ok := true
			for _, f := range fields {
				ok = ok && strings.Contains(line, f)
			}
			if ok {
				return
			}
		case <-timeout:
			t.Fatalf("missing log fields %v", fields)
		}
	}
}

func exampleNacos(t *testing.T) config.Agent {
	t.Helper()
	var a config.Agent
	if err := config.Read("../../examples/nacos/agent.json", &a); err != nil {
		t.Fatal(err)
	}
	t.Setenv(a.CredentialRef, "controller-secret-fixture")
	t.Setenv(a.Nacos.UsernameRef, "user-secret-fixture")
	t.Setenv(a.Nacos.PasswordRef, "nacos-secret-fixture")
	a.Database = filepath.Join(t.TempDir(), "agent.db")
	one := 1
	a.PollSeconds = &one
	return a
}

func TestNacosSettings(t *testing.T) {
	a := exampleNacos(t)
	db, err := store.Open(a.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := prepareAgent(a, db); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*config.Agent){
		func(c *config.Agent) { c.Provider = "file" }, func(c *config.Agent) { c.Provider = "gateway-api" },
		func(c *config.Agent) { c.Nacos.PasswordRef = c.CredentialRef }, func(c *config.Agent) { c.Nacos.UsernameRef = "MISSING_PORTOLAN_FIXTURE" },
		func(c *config.Agent) { c.Path = "local" }, func(c *config.Agent) { c.Nacos = nil },
	} {
		c := a
		n := *a.Nacos
		c.Nacos = &n
		change(&c)
		if _, err := prepareAgent(c, db); err == nil {
			t.Fatal("accepted invalid provider configuration")
		}
	}
}

// Exercise the CLI and the supervisor with independent poll and receipt timing.
func TestNacosAgentAttemptsAndLateReceipt(t *testing.T) {
	a := exampleNacos(t)
	var phase atomic.Int32
	const both = "backends: [{name: demo, addresses: [192.0.2.1]}]\npublications: [{hostname: private-doc.example}]"
	ns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := phase.Load()
		if strings.HasSuffix(r.URL.Path, "/login") {
			if i == 0 {
				http.Error(w, "secret-fixture", 403)
				return
			}
			_, _ = w.Write([]byte(`{"accessToken":"auth-secret-fixture","tokenTtl":1000}`))
			return
		}
		doc := both
		switch i {
		case 2:
			http.Error(w, "secret-fixture", 500)
			return
		case 3:
			doc = both + "\nsecret-fixture: rejected"
		case 4:
			doc = "backends: []"
		case 7:
			_, _ = w.Write([]byte(`{"code":20004,"code":0,"data":{"content":"backends: []\npublications: []"}}`))
			return
		case 10:
			_, _ = w.Write([]byte(`{"code":0,"data":{"content":"# \uD800\nbackends: []\npublications: []"}}`))
			return
		case 9:
			_, _ = w.Write([]byte("{\"code\":0,\"data\":{\"content\":\"# \xff\\nbackends: []\\npublications: []\"}}"))
			return
		case 8:
			_, _ = w.Write([]byte(strings.Repeat(" ", (8<<20)+1)))
			return
		case 5:
			doc = "backends: [{name: demo, addresses: [192.0.2.1]}]"
		case 6:
			doc = "backends: []\npublications: []"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"content": doc}})
	}))
	defer ns.Close()
	a.Nacos.URL = ns.URL + "/nacos"
	var requests atomic.Int32
	hold, release := make(chan struct{}), make(chan struct{})
	controller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var s p.Snapshot
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			t.Error(err)
			return
		}
		count := requests.Add(1)
		switch count {
		case 1, 2:
			if s.Version != 8 || len(s.Ready) != 1 || len(s.Backends) != 1 {
				t.Error("invalid first document or replay")
			}
			if count == 1 {
				http.Error(w, "secret-fixture", 403)
				return
			}
			close(hold)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		case 3:
			if s.Version != 9 || len(s.Ready) != 0 || len(s.Backends) != 1 {
				t.Error("invalid backend-only update")
			}
			http.Error(w, "secret-fixture", 502)
			return
		case 4:
			if s.Version != 10 || len(s.Ready) != 0 || len(s.Backends) != 0 {
				t.Error("invalid clear")
			}
		}
		w.WriteHeader(204)
	}))
	defer controller.Close()
	a.Controller = controller.URL
	db, err := store.Open(a.Database)
	if err != nil {
		t.Fatal(err)
	}
	// A legacy DB has a saved v7 but no confirmation.
	if err := db.Save("snapshot", p.Snapshot{Format: p.IndependentFormat, Ready: []p.Declaration{}, Waiting: []p.Pending{}, Backends: []p.Backend{}, Source: a.Source, Version: 7, Synced: true}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(t.TempDir(), "agent.json")
	writeFileConfig(t, cfg, a)
	lines := make(pollLog, 100)
	prev := log.Writer()
	log.SetOutput(lines)
	defer log.SetOutput(prev)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, []string{"agent", cfg}) }()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("agent exit %v", err)
		}
	}()
	lines.expect(t, "round=1 ", "stage=read", "confirmed_version=0")
	phase.Store(1)
	lines.expect(t, "stage=report", "result=not_accepted", "attempted_version=8 ", "valid_config=true", "confirmed_version=0")
	select {
	case <-hold:
	case <-time.After(4 * time.Second):
		t.Fatal("no retry")
	}
	phase.Store(2)
	lines.expect(t, "round=4 ", "stage=read", "confirmed_version=0")
	close(release)
	lines.expect(t, "round=3 ", "result=confirmed ", "latest_round=4 ", "latest_stage=read", "latest_result=failed", "confirmed_version=8")
	phase.Store(3)
	lines.expect(t, "stage=validate", "confirmed_version=8")
	phase.Store(4)
	lines.expect(t, "stage=validate", "confirmed_version=8")
	phase.Store(7)
	lines.expect(t, "stage=read", "duplicate field", "confirmed_version=8")
	phase.Store(8)
	lines.expect(t, "stage=read", "response exceeds", "confirmed_version=8")
	phase.Store(9)
	lines.expect(t, "stage=read", "invalid UTF-8", "confirmed_version=8")
	phase.Store(10)
	lines.expect(t, "stage=read", "invalid Unicode escape", "confirmed_version=8")
	if requests.Load() != 2 {
		t.Fatal("invalid round submitted a snapshot")
	}
	phase.Store(5)
	lines.expect(t, "stage=report", "result=receipt_unknown", "attempted_version=9 ", "confirmed_version=8")
	phase.Store(2)
	lines.expect(t, "stage=read", "confirmed_version=8")
	phase.Store(6)
	lines.expect(t, "stage=report", "result=confirmed ", "confirmed_version=10")
}

// The first valid document is known even before its first receipt is available.
func TestNacosFirstReportPending(t *testing.T) {
	for _, previous := range []uint64{0, 7} {
		t.Run(strconv.FormatUint(previous, 10), func(t *testing.T) { testPendingReceipt(t, previous) })
	}
}

func testPendingReceipt(t *testing.T, previous uint64) {
	a := exampleNacos(t)
	var reads atomic.Uint32
	ns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/login") {
			_, _ = w.Write([]byte(`{"accessToken":"fixture","tokenTtl":100}`))
			return
		}
		if reads.Add(1) > 1 {
			http.Error(w, "unavailable", 503)
			return
		}
		_, _ = w.Write([]byte(`{"code":0,"data":{"content":"backends: []\npublications: []"}}`))
	}))
	defer ns.Close()
	release := make(chan struct{})
	ctrl := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var s p.Snapshot
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			t.Error(err)
			return
		}
		select {
		case <-release:
			w.WriteHeader(204)
		case <-r.Context().Done():
		}
	}))
	defer ctrl.Close()
	a.Controller = ctrl.URL
	a.Nacos.URL = ns.URL
	if previous > 0 {
		db, err := store.Open(a.Database)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Save("snapshot", p.Snapshot{Format: p.IndependentFormat, Ready: []p.Declaration{}, Waiting: []p.Pending{}, Backends: []p.Backend{}, Source: a.Source, Version: previous, Synced: true}); err != nil {
			t.Fatal(err)
		}
		if err := db.Save("confirmedVersion", previous); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "config.json")
	writeFileConfig(t, path, a)
	lines := make(pollLog, 25)
	prev := log.Writer()
	log.SetOutput(lines)
	defer log.SetOutput(prev)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, []string{"agent", path}) }()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("agent exit %v", err)
		}
	}()
	lines.expect(t, "round=2 ", "stage=read", "valid_config=true", "confirmed_version="+strconv.FormatUint(previous, 10))
	close(release)
	lines.expect(t, "round=1 ", "result=confirmed ", "latest_round=2 ", "latest_stage=read", "latest_reason=\"Nacos read: HTTP 503\"", "confirmed_version="+strconv.FormatUint(previous+1, 10))
}

func TestNacosRedirectStopsBeforeReport(t *testing.T) {
	for _, redirectLogin := range []bool{true, false} {
		t.Run(map[bool]string{true: "login", false: "read"}[redirectLogin], func(t *testing.T) {
			a := exampleNacos(t)
			var unexpected atomic.Int32
			other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { unexpected.Add(1) }))
			defer other.Close()
			ns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !redirectLogin && strings.HasSuffix(r.URL.Path, "/login") {
					_, _ = w.Write([]byte(`{"accessToken":"fixture","tokenTtl":3600}`))
					return
				}
				http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
			}))
			defer ns.Close()
			a.Nacos.URL = ns.URL
			a.Controller = other.URL
			cfg := filepath.Join(t.TempDir(), "config.json")
			writeFileConfig(t, cfg, a)
			lines := make(pollLog, 25)
			prev := log.Writer()
			log.SetOutput(lines)
			defer log.SetOutput(prev)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- run(ctx, []string{"agent", cfg}) }()
			defer func() {
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Errorf("agent exit %v", err)
				}
			}()
			lines.expect(t, "stage=read", "result=failed", "HTTP 307", "valid_config=false", "confirmed_version=0")
			if unexpected.Load() != 0 {
				t.Fatal("redirect or report reached destination")
			}
		})
	}
}

func TestNacosInFlightCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, pendingAt, stage string
		cause                  error
	}{
		{"reload during login", "login", "read", errSourceReplaced},
		{"reload during config read", "config", "read", errSourceReplaced},
		{"shutdown during config read", "config", "read", context.Canceled},
		{"reload during delivery", "delivery", "report", errSourceReplaced},
		{"shutdown during delivery", "delivery", "report", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pending := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				login := strings.HasSuffix(r.URL.Path, "/login")
				if login {
					_ = r.ParseForm()
				}
				if login && tc.pendingAt == "login" || !login && tc.pendingAt == "config" {
					close(pending)
					<-r.Context().Done()
					return
				}
				if login {
					_, _ = w.Write([]byte(`{"accessToken":"fixture","tokenTtl":100}`))
					return
				}
				_, _ = w.Write([]byte(`{"code":0,"data":{"content":"backends: []\npublications: []"}}`))
			}))
			defer server.Close()
			cfg := exampleNacos(t)
			cfg.Nacos.URL = server.URL
			db, err := store.Open(cfg.Database)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			src, err := prepareAgent(cfg, db)
			if err != nil {
				t.Fatal(err)
			}
			d := &pollDiagnostics{confirmed: 7}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			done := make(chan error, 1)
			go func() {
				done <- src.nacos.watch(ctx, d, func(p.Snapshot, pollAttempt) error {
					if tc.pendingAt != "delivery" {
						t.Error("snapshot delivered during pending read")
						return errors.New("unexpected delivery")
					}
					close(pending)
					<-ctx.Done()
					return ctx.Err()
				})
			}()
			select {
			case <-pending:
			case <-time.After(3 * time.Second):
				t.Fatalf("poll did not reach %s", tc.pendingAt)
			}
			cancel(tc.cause)
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("watch exited with %v", err)
			}
			if d.valid != (tc.pendingAt == "delivery") || d.confirmed != 7 {
				t.Fatal("cancellation changed document or receipt state")
			}
			if tc.cause == errSourceReplaced {
				o := d.latest
				if o.round != 1 || o.coordinate != src.nacos.coordinate || o.stage != tc.stage || o.result != "superseded" || o.reason != tc.cause.Error() || o.version != 0 {
					t.Fatalf("unexpected superseded outcome: %+v", o)
				}
			} else if d.latest.round != 0 {
				t.Fatal("shutdown recorded as a replacement")
			}
		})
	}
}
