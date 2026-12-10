package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/config"
	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
)

// Exercise the daemon entry point: an offline entrance must not lock out a
// source or leave the previous automatic policy active after credential rotation.
func TestControllerReloadWhileTargetOffline(t *testing.T) {
	var online atomic.Bool
	var writes atomic.Int32
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	addr := ln.Addr().String()
	ln.Close()
	dir := t.TempDir()
	path := filepath.Join(dir, "controller.json")
	cfg := config.Controller{Listen: addr, Database: filepath.Join(dir, "controller.db"), AdminCredential: "TEST_ADMIN", SourceCredentials: map[string]string{"sea": "TEST_SOURCE_1"},
		Platform:    plan.Platform{Targets: map[string]plan.Target{"edge": {Type: "caddy", Port: 443}}, Policies: map[string]plan.Policy{"publish": {Mode: "auto", Targets: map[string]plan.Options{"edge": {}}}}, Bindings: []plan.Binding{{Source: "sea", Gateway: "gw/public", Listener: "https", DefaultPolicy: "publish"}}},
		Connections: map[string]config.Connection{"edge": {URL: edge.URL, Server: "front", Identity: "edge-device", Listen: ":443"}}}
	writeConfig := func() {
		b, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path+".new", b, 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig()
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, path) }()
	defer func() {
		stop()
		if err := <-done; err != nil && err != context.Canceled {
			t.Errorf("controller stopped: %v", err)
		}
	}()
	s := p.Snapshot{Source: "sea", Version: 1, Synced: true, Ready: []p.Declaration{{Ref: p.Ref{Object: "apps/test", Parent: "gw/public:https", Host: "app.example.com"}, Gateway: "gw/public", Listener: "https", Addresses: []string{"192.0.2.1"}}}}
	body, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, token string, body []byte) (int, controller.Output) {
		req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+path, bytes.NewReader(body))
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
	cfg.SourceCredentials["sea"] = "TEST_SOURCE_2"
	cfg.Platform.Policies["publish"] = plan.Policy{Mode: "manual", Targets: map[string]plan.Options{"edge": {}}}
	writeConfig()
	await("credential or manual policy not installed", func() bool {
		// A duplicate source report also wakes the configuration reader.
		status, _ := request("POST", "/snapshot", "old", body)
		_, out := request("GET", "/plan", "admin", nil)
		return status == 401 && len(out.Steps) == 1 && out.Steps[0].Mode == "manual"
	})
	if status, _ := request("POST", "/snapshot", "new", body); status != 204 {
		t.Fatalf("replacement credential returned %d", status)
	}
	online.Store(true)
	await("recovered target did not return to the plan", func() bool {
		_, out := request("GET", "/plan", "admin", nil)
		return len(out.Steps) == 1 && out.Steps[0].Action == "create"
	})
	if writes.Load() != 0 {
		t.Fatal("recovery used obsolete automatic authority")
	}
}
