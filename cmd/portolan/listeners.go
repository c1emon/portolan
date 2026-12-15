package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/c1emon/portolan/internal/config"
)

func closeListeners(listeners []net.Listener) {
	for _, l := range listeners {
		l.Close()
	}
}

func bindController(cfg config.Controller, listen func(string, string) (net.Listener, error)) ([]net.Listener, *tls.Config, error) {
	var secure *tls.Config
	if cfg.Cert != "" || cfg.Key != "" {
		if cfg.Cert == "" || cfg.Key == "" {
			return nil, nil, errors.New("controller TLS requires both cert and key")
		}
		pair, err := tls.LoadX509KeyPair(cfg.Cert, cfg.Key)
		if err != nil {
			return nil, nil, fmt.Errorf("controller TLS: %w", err)
		}
		secure = &tls.Config{Certificates: []tls.Certificate{pair}}
	} else {
		for _, addr := range cfg.Listen {
			host, _, err := net.SplitHostPort(addr)
			if err != nil || !config.Loopback(host) {
				return nil, nil, errors.New("remote controller listener requires TLS")
			}
		}
	}
	var listeners []net.Listener
	for _, addr := range cfg.Listen {
		l, err := listen("tcp", addr)
		if err != nil {
			closeListeners(listeners)
			return nil, nil, err
		}
		listeners = append(listeners, l)
		if secure == nil {
			tcp, ok := l.Addr().(*net.TCPAddr)
			if !ok || !tcp.IP.IsLoopback() {
				closeListeners(listeners)
				return nil, nil, errors.New("plaintext listener bound outside loopback")
			}
		}
	}
	return listeners, secure, nil
}

// One server owns every entrance. A failed Serve must stop its peers and
// join the reconciliation loop before the caller closes the database.
func runListeners(ctx context.Context, listeners []net.Listener, secure *tls.Config, handler http.Handler, reconcile func(context.Context) error) error {
	srv := &http.Server{Handler: handler, TLSConfig: secure, ReadHeaderTimeout: 5 * time.Second}
	sub, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, len(listeners)+1)
	for _, l := range listeners {
		go func() {
			if secure != nil {
				done <- srv.ServeTLS(l, "", "")
			} else {
				done <- srv.Serve(l)
			}
		}()
	}
	go func() { done <- reconcile(sub) }()
	err := <-done
	stop()
	srv.Close()
	for range listeners {
		<-done
	}
	return err
}
