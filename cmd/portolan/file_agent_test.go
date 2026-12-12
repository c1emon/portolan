package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/config"
	p "github.com/c1emon/portolan/internal/publication"
	"github.com/c1emon/portolan/internal/store"
)

func writeFileConfig(t *testing.T, path string, cfg config.Agent) {
	t.Helper()
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestFileAgentRestartAfterLostReply(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "services.yaml")
	cfgPath := filepath.Join(dir, "agent.json")
	reports := make(chan p.Snapshot, 10)
	var first atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/snapshot" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("wrong endpoint or credential")
			http.Error(w, "unauthorized", 401)
			return
		}
		var s p.Snapshot
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			t.Error(err)
			return
		}
		if !first.Swap(true) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
		} else {
			w.WriteHeader(204)
		}
		reports <- s
	}))
	defer server.Close()
	t.Setenv("PORTOLAN_FILE_FIXTURE", "fixture")
	one := 1
	writeFileConfig(t, cfgPath, config.Agent{Provider: "file", Source: "file", Path: path, PollSeconds: &one, Controller: server.URL, Database: filepath.Join(dir, "file.db"), CredentialRef: "PORTOLAN_FILE_FIXTURE"})
	replace := func(doc string) {
		t.Helper()
		tmp := filepath.Join(dir, "next")
		if err := os.WriteFile(tmp, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
	}
	a := "publications: [{hostname: blog.example}]"
	replace(a)
	start := func() func() {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- run(ctx, []string{"agent", cfgPath}) }()
		return func() {
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("agent exit: %v", err)
			}
		}
	}
	expect := func(version uint64, n int) {
		t.Helper()
		select {
		case s := <-reports:
			if s.Version != version || s.Format != p.IndependentFormat || s.Source != "file" || s.Path != path || len(s.Ready) != n {
				t.Fatalf("unexpected snapshot version %d (%d publications)", s.Version, len(s.Ready))
			}
		case <-time.After(3 * time.Second):
			t.Fatal("agent failed to report")
		}
	}
	stop := start()
	expect(1, 1)
	stop()
	replace("# equivalent after restart\n" + a)
	stop = start()
	defer stop()
	expect(1, 1)
	replace("backends: []\npublications: []")
	expect(2, 0)
	replace(a)
	expect(3, 1)
}

func TestFileCandidateKeepsActiveSourceDuringReadFailure(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, "original.yaml")
	candidate := filepath.Join(dir, "candidate.yaml")
	write := func(path, host string) {
		t.Helper()
		tmp := path + ".next"
		if err := os.WriteFile(tmp, []byte("publications: [{hostname: "+host+"}]"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
	}
	write(original, "first.example")
	reports := make(chan p.Snapshot, 20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var s p.Snapshot
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			t.Error(err)
			return
		}
		w.WriteHeader(204)
		reports <- s
	}))
	defer server.Close()
	db, err := store.Open(filepath.Join(dir, "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Setenv("PORTOLAN_FILE_FIXTURE", "fixture")
	one := 1
	initial := config.Agent{Provider: "file", Source: "infra", Controller: server.URL, CredentialRef: "PORTOLAN_FILE_FIXTURE", Path: original, PollSeconds: &one}
	next := initial
	next.Path = candidate
	started := make(chan struct{})
	prepare := func(c config.Agent) (agentSource, error) {
		s, err := prepareAgent(c, db)
		if err == nil && c.Path == candidate {
			watch := s.watch
			s.watch = func(ctx context.Context, report func(context.Context, p.Snapshot) error, onError func(error)) error {
				var signalled bool
				return watch(ctx, report, func(err error) {
					if !signalled {
						close(started)
						signalled = true
					}
					onError(err)
				})
			}
		}
		return s, err
	}
	ctx, cancel := context.WithCancel(t.Context())
	ticks := make(chan time.Time, 1)
	done := make(chan error, 1)
	go func() {
		done <- superviseAgent(ctx, initial, func() (config.Agent, error) { return next, nil }, ticks, prepare)
	}()
	defer func() { cancel(); <-done }()
	waitHost := func(host string) {
		t.Helper()
		timeout := time.After(3 * time.Second)
		for {
			select {
			case s := <-reports:
				if len(s.Ready) != 1 {
					t.Fatal("unexpected withdrawal")
				}
				if s.Ready[0].Host == host {
					return
				}
			case <-timeout:
				t.Fatalf("missing report for %s", host)
			}
		}
	}
	waitHost("first.example")
	ticks <- time.Now()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("missing candidate diagnostic")
	}
	write(original, "still-active.example")
	waitHost("still-active.example")
	write(candidate, "replacement.example")
	waitHost("replacement.example")
}

func TestFileProviderConfiguration(t *testing.T) {
	t.Setenv("PORTOLAN_FILE_FIXTURE", "fixture")
	a := config.Agent{Provider: "file", Source: "infra", Path: "services.yaml", Controller: "http://localhost:8080", CredentialRef: "PORTOLAN_FILE_FIXTURE"}
	if d, err := a.PollInterval(); err != nil || d != 10*time.Second {
		t.Fatal("invalid default poll interval")
	}
	if _, err := prepareAgent(a, store.DB{}); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*config.Agent){
		func(c *config.Agent) { zero := 0; c.PollSeconds = &zero }, func(c *config.Agent) { c.Provider = "unknown" }, func(c *config.Agent) { c.Path = "" },
		func(c *config.Agent) { c.Namespaces = []string{} }, func(c *config.Agent) { c.Provider = "gateway-api" }, func(c *config.Agent) { c.GatewayBackends = map[string]string{} },
	} {
		c := a
		change(&c)
		if _, err := prepareAgent(c, store.DB{}); err == nil {
			t.Fatal("invalid provider configuration accepted")
		}
	}
}

func TestLegacyAgentDatabaseFailsBeforeWatch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.json")
	cfg := config.Agent{Provider: "file", Source: "old", Database: filepath.Join(dir, "agent.db")}
	writeFileConfig(t, path, cfg)
	db, err := store.Open(cfg.Database)
	if err != nil {
		t.Fatal(err)
	}
	if err = db.Save("snapshot", p.Snapshot{Source: "old", Version: 1, Format: 2, Synced: true}); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	if err = runAgent(t.Context(), path); err == nil || err.Error() != "incompatible agent database" {
		t.Fatal(err)
	}
}
