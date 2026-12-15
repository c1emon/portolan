package main

import (
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/config"
)

func assertReleased(t *testing.T, addr string) {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
}

func TestListenerPreflight(t *testing.T) {
	for _, addrs := range []config.ListenAddresses{{":9080"}, {"0.0.0.0:9080"}, {"[::]:9080"}, {"localhost:0", "192.0.2.1:9080"}} {
		if _, _, err := bindController(config.Controller{Listen: addrs}, func(string, string) (net.Listener, error) { t.Fatal("bound before TLS validation"); return nil, nil }); err == nil {
			t.Fatal("plaintext accepted")
		}
	}
	var actual string
	_, _, err := bindController(config.Controller{Listen: config.ListenAddresses{"localhost:0"}}, func(string, string) (net.Listener, error) {
		l, err := net.Listen("tcp4", "0.0.0.0:0")
		if err == nil {
			actual = l.Addr().String()
		}
		return l, err
	})
	if err == nil || actual == "" {
		t.Fatal("actual bind not checked")
	}
	assertReleased(t, actual)
}

func TestListenerLifecycle(t *testing.T) {
	fixture := httptest.NewTLSServer(nil)
	defer fixture.Close()
	pair := fixture.TLS.Certificates[0]
	dir := t.TempDir()
	write := func(name, kind string, b []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: b}), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	keyFile := func(name string, k any) string {
		der, err := x509.MarshalPKCS8PrivateKey(k)
		if err != nil {
			t.Fatal(err)
		}
		return write(name, "PRIVATE KEY", der)
	}
	cert := write("cert", "CERTIFICATE", pair.Certificate[0])
	key := keyFile("key", pair.PrivateKey)
	_, wrong, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, files := range [][2]string{{cert, ""}, {"", key}, {cert, keyFile("wrong", wrong)}, {cert, key + ".missing"}} {
		cfg := config.Controller{Listen: config.ListenAddresses{"127.0.0.1:0"}, Cert: files[0], Key: files[1]}
		if _, _, err := bindController(cfg, func(string, string) (net.Listener, error) { t.Fatal("invalid TLS reached bind"); return nil, nil }); err == nil {
			t.Fatal("bad TLS accepted")
		}
	}
	for _, secure := range []bool{false, true} {
		cfg := config.Controller{Listen: config.ListenAddresses{"127.0.0.1:0", "localhost:0"}}
		client := &http.Client{Timeout: 3 * time.Second}
		scheme := "http://"
		if secure {
			cfg.Cert, cfg.Key = cert, key
			cfg.Listen[1] = ":0"
			client.Transport = fixture.Client().Transport
			scheme = "https://"
		}
		// Redirect the wildcard to loopback to keep test traffic local.
		ls, tc, err := bindController(cfg, func(network, addr string) (net.Listener, error) {
			if addr == ":0" {
				addr = "127.0.0.1:0"
			}
			return net.Listen(network, addr)
		})
		if err != nil {
			t.Fatal(err)
		}
		defer closeListeners(ls)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var loops atomic.Int32
		joined := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- runListeners(ctx, ls, tc, http.NotFoundHandler(), func(sub context.Context) error {
				loops.Add(1)
				<-sub.Done()
				close(joined)
				return sub.Err()
			})
		}()
		for _, l := range ls {
			resp, err := client.Get(scheme + l.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != 404 {
				t.Fatal(resp.Status)
			}
		}
		if secure {
			ls[1].Close()
		} else {
			cancel()
		}
		select {
		case err := <-done:
			if err == nil || errors.Is(err, context.Canceled) == secure || loops.Load() != 1 {
				t.Fatalf("unexpected exit %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("shutdown stalled")
		}
		select {
		case <-joined:
		default:
			t.Fatal("loop not joined")
		}
		for _, l := range ls {
			assertReleased(t, l.Addr().String())
		}
	}
}

func TestControllerInitFailure(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "config.json")
	ls, _, err := bindController(config.Controller{Listen: config.ListenAddresses{"127.0.0.1:0", "127.0.0.1:0"}}, net.Listen)
	if err != nil {
		t.Fatal(err)
	}
	a, b := ls[0].Addr().String(), ls[1].Addr().String()
	closeListeners(ls)
	if err := os.WriteFile(cfg, []byte(`{"listen":["`+a+`","`+b+`"],"database":"`+t.TempDir()+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := serve(t.Context(), cfg); err == nil {
		t.Fatal("opened directory")
	}
	assertReleased(t, a)
	assertReleased(t, b)
}
