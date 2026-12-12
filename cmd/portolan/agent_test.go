package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/agent"
	"github.com/c1emon/portolan/internal/config"
	"github.com/c1emon/portolan/internal/publication"
	"github.com/c1emon/portolan/internal/store"
)

func TestAgentKeepsReportingUntilReplacementSyncs(t *testing.T) {
	// A watcher with an unsynced or RBAC-denied namespace cannot emit a snapshot.
	type scope struct {
		names   []string
		changes chan publication.Snapshot
		stopped chan error
	}
	original := &scope{[]string{"apps"}, make(chan publication.Snapshot, 1), make(chan error, 1)}
	expanded := &scope{[]string{"apps", "other"}, make(chan publication.Snapshot, 1), make(chan error, 1)}
	initial := config.Agent{Source: "sea", Namespaces: original.names}
	var mu sync.Mutex
	cfg := initial
	read := func() (config.Agent, error) { mu.Lock(); defer mu.Unlock(); return cfg, nil }
	ticks := make(chan time.Time, 1)
	started := make(chan *scope, 2)
	reports := make(chan publication.Snapshot, 4)
	var lost atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var snapshot publication.Snapshot
		if err := json.NewDecoder(r.Body).Decode(&snapshot); err != nil {
			t.Error(err)
			return
		}
		reports <- snapshot
		switch snapshot.Waiting[0].Reason {
		case "unauthorized replacement":
			w.WriteHeader(http.StatusUnauthorized)
			return
		case "forbidden replacement":
			w.WriteHeader(http.StatusForbidden)
			return
		case "downgraded replacement":
			http.Error(w, "snapshot format downgrade", http.StatusConflict)
			return
		case "malformed replacement":
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		case "oversized replacement":
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			return
		case "new-scope-synced":
			if !lost.Swap(true) {
				// The server received this version, but no receipt reaches the reporter.
				conn, _, err := http.NewResponseController(w).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				conn.Close()
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	db, err := store.Open(filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	reporter := agent.Reporter{DB: db, URL: server.URL, HTTP: server.Client(), Token: "fixture"}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	prepare := func(c config.Agent) (agentSource, error) {
		w := original
		if slices.Equal(c.Namespaces, expanded.names) {
			w = expanded
		}
		return agentSource{
			watch: func(ctx context.Context, report func(context.Context, publication.Snapshot) error, _ func(error)) error {
				defer func() { w.stopped <- context.Cause(ctx) }()
				started <- w
				for {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case s := <-w.changes:
						if err := report(ctx, s); err != nil {
							return err
						}
					}
				}
			},
			report: reporter.ReportVersion,
		}, nil
	}
	go func() { done <- superviseAgent(ctx, initial, read, ticks, prepare) }()
	defer func() { cancel(); <-done }()
	waitStart := func(expect *scope) {
		t.Helper()
		select {
		case got := <-started:
			if got != expect {
				t.Fatal("unexpected watcher")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("watcher failed to start")
		}
	}
	report := func(w *scope, value string) uint64 {
		t.Helper()
		w.changes <- publication.Snapshot{Format: publication.IndependentFormat, Source: "sea", Synced: true, Waiting: []publication.Pending{{Ref: publication.Ref{Object: "apps/site", Parent: "edge/public"}, Reason: value}}}
		select {
		case got := <-reports:
			if got.Waiting[0].Reason != value {
				t.Fatalf("got report %q, want %q", got.Waiting[0].Reason, value)
			}
			return got.Version
		case <-time.After(2 * time.Second):
			t.Fatal("lost report", value)
		}
		return 0
	}
	waitStart(original)
	report(original, "before-reload")
	mu.Lock()
	cfg.Namespaces = expanded.names
	mu.Unlock()
	ticks <- time.Now()
	waitStart(expanded)
	report(original, "new-vip-during-candidate-sync")
	for _, message := range []string{"unauthorized replacement", "forbidden replacement", "downgraded replacement", "malformed replacement", "oversized replacement"} {
		report(expanded, message)
		report(original, "original after "+message)
	}
	unknown := report(expanded, "new-scope-synced")
	select {
	case cause := <-original.stopped:
		if cause != errSourceReplaced {
			t.Fatalf("replacement cancellation cause: %v", cause)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("old reporter still active after lost candidate receipt")
	}
	if retry := report(expanded, "new-scope-synced"); retry != unknown {
		t.Fatalf("retry changed durable version from %d to %d", unknown, retry)
	}
}
