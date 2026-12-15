package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/config"
	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
)

func controllerFixture(dir, addr, url string) config.Controller {
	return config.Controller{Listen: config.ListenAddresses{addr}, Database: filepath.Join(dir, "controller.db"), AdminCredential: "TEST_ADMIN", SourceCredentials: map[string]string{"sea": "TEST_SOURCE_1"},
		Platform:    plan.Platform{BackendSources: map[string]plan.BackendSource{"vip": {Source: "sea", Gateway: "gw/public"}}, Targets: map[string]plan.Target{"edge": {Type: "caddy", Port: 443}}, Policies: map[string]plan.Policy{"publish": {Mode: "auto", Targets: map[string]plan.Options{"edge": {}}}}, Bindings: []plan.Binding{{Source: "sea", Gateway: "gw/public", Listener: "https", DefaultPolicy: "publish", AllowedPolicies: []string{"publish"}, Entrance: "edge", DefaultBackend: "vip", AllowedBackends: []string{"vip"}}}},
		Connections: map[string]config.Connection{"edge": {URL: url, Server: "front", Identity: "edge-device", Listen: ":443"}}}
}

// A failed candidate cannot rotate identity independently of its policy.
func TestControllerReloadWhileTargetOffline(t *testing.T) {
	t.Run("candidate_recovers", func(t *testing.T) { testOfflineReload(t, false, true) })
	t.Run("single_to_array", func(t *testing.T) { testOfflineReload(t, false, false) })
	t.Run("original_recovers", func(t *testing.T) { testOfflineReload(t, true, false) })
}
func testOfflineReload(t *testing.T, invalid, multi bool) {
	var online atomic.Bool
	var writes, requests atomic.Int32
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if !online.Load() {
			http.Error(w, "offline", 503)
			return
		}
		if r.Method != "GET" {
			writes.Add(1)
			http.Error(w, "unexpected write", 400)
			return
		}
		w.Header().Set("ETag", `"config"`)
		io.WriteString(w, `{"@id":"edge-device","listen":[":443"],"routes":[]}`)
	}))
	defer edge.Close()
	t.Setenv("TEST_ADMIN", "admin")
	t.Setenv("TEST_SOURCE_1", "old")
	t.Setenv("TEST_SOURCE_2", "new")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if ln.Addr().String() > peer.Addr().String() {
		ln, peer = peer, ln
	}
	addr, readAddr := ln.Addr().String(), peer.Addr().String()
	ln.Close()
	defer peer.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "controller.json")
	cfg := controllerFixture(dir, addr, edge.URL)
	if invalid {
		cfg.Platform.Policies["publish"] = plan.Policy{Mode: "manual", Targets: map[string]plan.Options{"edge": {}}}
	}
	single := false
	writeConfig := func() {
		b, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if single {
			b = bytes.Replace(b, []byte(`["`+addr+`"]`), []byte(`"`+addr+`"`), 1)
		}
		if err = os.WriteFile(path+".new", b, 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
	}
	cfg.Platform.Targets["legacy"] = plan.Target{Type: "oxidns"}
	cfg.Connections["legacy"] = config.Connection{CredentialRef: "sensitive-ref"}
	writeConfig()
	if err := serve(t.Context(), path); err == nil || !strings.Contains(err.Error(), "oxidns removed") || requests.Load() != 0 {
		t.Fatal("startup accepted retired target or contacted a publisher")
	}
	delete(cfg.Platform.Targets, "legacy")
	delete(cfg.Connections, "legacy")
	cfg.Listen = append(cfg.Listen, readAddr)
	writeConfig()
	for _, existing := range []bool{false, true} {
		if existing {
			if err := os.WriteFile(cfg.Database, []byte("sentinel"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := serve(t.Context(), path); err == nil || !strings.Contains(err.Error(), readAddr) || requests.Load() != 0 {
			t.Fatalf("bind failure: %v", err)
		}
		b, err := os.ReadFile(cfg.Database)
		if existing && (err != nil || string(b) != "sentinel") || !existing && !errors.Is(err, os.ErrNotExist) {
			t.Fatal("database touched before bind")
		}
		assertReleased(t, addr)
	}
	if err := os.Remove(cfg.Database); err != nil {
		t.Fatal(err)
	}
	peer.Close()
	if !multi {
		cfg.Listen = cfg.Listen[:1]
		readAddr = addr
		single = true
	}
	writeConfig()
	logs := &reloadLog{}
	previous := log.Writer()
	log.SetOutput(logs)
	defer log.SetOutput(previous)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, path) }()
	defer func() {
		stop()
		if err := <-done; err != nil && err != context.Canceled {
			t.Errorf("controller stopped: %v", err)
		}
	}()
	s := p.Snapshot{Format: p.IndependentFormat, Waiting: []p.Pending{}, Backends: []p.Backend{{Name: "vip", Gateway: "gw/public", Object: "gw/public", Addresses: []string{"192.0.2.1"}}}, Source: "sea", Version: 1, Synced: true, Ready: []p.Declaration{{Ref: p.Ref{Object: "apps/test", Parent: "gw/public:https", Host: "app.example.com"}, Gateway: "gw/public", Listener: "https", Backend: "vip"}}}
	body, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, token string, body []byte) (int, controller.Output) {
		endpoint := addr
		if method == "GET" {
			endpoint = readAddr
		}
		req, err := http.NewRequestWithContext(ctx, method, "http://"+endpoint+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		var out controller.Output
		if err != nil {
			return 0, out
		}
		defer resp.Body.Close()
		if method == "GET" && resp.StatusCode == 200 {
			if err = json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatal(err)
			}
		}
		return resp.StatusCode, out
	}
	await := func(desc string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(12 * time.Second)
		for time.Now().Before(deadline) {
			if ok() {
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatal(desc)
	}
	await("offline target prevented snapshot acceptance", func() bool { status, _ := request("POST", "/snapshot", "old", body); return status == 204 })
	single = false
	cfg.SourceCredentials["sea"] = "TEST_SOURCE_2"
	if multi {
		cfg.Listen = cfg.Listen[:1]
		writeConfig()
		await("listener change not rejected", func() bool { request("POST", "/snapshot", "old", body); return logs.restart.Load() })
		if status, _ := request("GET", "/plan", "admin", nil); status != 200 {
			t.Fatal("second listener lost")
		}
		if status, _ := request("GET", "/plan", "old", nil); status == 200 {
			t.Fatal("source allowed admin access")
		}
		if status, _ := request("POST", "/snapshot", "new", body); status != 401 {
			t.Fatal("credential changed on restart-only reload")
		}
		cfg.Listen = append(cfg.Listen, readAddr)
		slices.Reverse(cfg.Listen)
	}
	cfg.Platform.Targets["legacy"] = plan.Target{Type: "oxidns"}
	cfg.Connections["legacy"] = config.Connection{CredentialRef: "sensitive-ref"}
	writeConfig()
	await("retired target was not diagnosed", func() bool {
		request("POST", "/snapshot", "old", body)
		return logs.rejected.Load()
	})
	if status, _ := request("POST", "/snapshot", "new", body); status != 401 || logs.leaked.Load() {
		t.Fatal("rejected reload installed credentials or leaked config")
	}
	if status, _ := request("POST", "/snapshot", "old", body); status != 204 {
		t.Fatal("old credential lost")
	}
	if invalid {
		online.Store(true)
		await("rejected candidate blocked recovery of active config", func() bool {
			status, _ := request("POST", "/snapshot", "old", body)
			_, out := request("GET", "/plan", "admin", nil)
			return status == 204 && len(out.Steps) == 1 && out.Steps[0].Action == "create"
		})
		if writes.Load() != 0 {
			t.Fatal("manual policy changed")
		}
		return
	}
	delete(cfg.Platform.Targets, "legacy")
	delete(cfg.Connections, "legacy")
	cfg.Platform.Policies["publish"] = plan.Policy{Mode: "manual", Targets: map[string]plan.Options{"edge": {}}}
	writeConfig()
	await("offline candidate not checked", func() bool { request("POST", "/snapshot", "old", body); return logs.offline.Load() })
	if status, _ := request("POST", "/snapshot", "new", body); status != 401 {
		t.Fatal("offline candidate activated credentials")
	}
	online.Store(true)
	await("credential or manual policy not installed", func() bool {
		// A duplicate source report also wakes the configuration reader.
		status, _ := request("POST", "/snapshot", "old", body)
		_, out := request("GET", "/plan", "admin", nil)
		return status == 401 && len(out.Steps) == 1 && out.Steps[0].Mode == "manual"
	})
	if status, _ := request("POST", "/snapshot", "new", body); status != 204 {
		t.Fatalf("replacement credential returned %d", status)
	}
	await("recovered target did not return to the plan", func() bool {
		_, out := request("GET", "/plan", "admin", nil)
		return len(out.Steps) == 1 && out.Steps[0].Action == "create"
	})
	if writes.Load() != 0 {
		t.Fatal("recovery used obsolete automatic authority")
	}
}

type reloadLog struct{ restart, rejected, leaked, offline atomic.Bool }

func (l *reloadLog) Write(b []byte) (int, error) {
	if bytes.Contains(b, []byte("require restart")) {
		l.restart.Store(true)
	}
	if bytes.Contains(b, []byte("unverified target identity")) {
		l.offline.Store(true)
	}
	if bytes.Contains(b, []byte("sensitive-ref")) {
		l.leaked.Store(true)
	}
	if bytes.Contains(b, []byte("oxidns removed")) && bytes.Contains(b, []byte("legacy")) {
		l.rejected.Store(true)
	}
	return len(b), nil
}

func TestListenerFailureCancelsReload(t *testing.T) {
	t.Setenv("TEST_ADMIN", "admin")
	t.Setenv("TEST_SOURCE_1", "old")
	active := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"@id":"edge-device","listen":[":443"],"routes":[]}`)
	}))
	defer active.Close()
	started, canceled := make(chan struct{}), make(chan struct{})
	candidate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(canceled)
	}))
	defer candidate.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	dir := t.TempDir()
	path := filepath.Join(dir, "controller.json")
	cfg := controllerFixture(dir, "127.0.0.1:0", active.URL)
	ls, tc, err := bindController(cfg, net.Listen)
	if err != nil {
		t.Fatal(err)
	}
	defer closeListeners(ls)

	// Queue the candidate for the first refresh, after startup has used cfg.
	next := controllerFixture(dir, cfg.Listen[0], candidate.URL)
	data, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- serveBound(ctx, path, cfg, ls, tc) }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("startup failed: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("reload did not start")
	}
	if err := ls[0].Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		cancel()
		<-done
		t.Fatal("listener failure did not cancel candidate identity check")
	}
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
			t.Fatalf("expected listener error, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("controller did not stop")
	}
}
