package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"syscall"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	gw "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"

	"github.com/c1emon/portolan/internal/agent"
	"github.com/c1emon/portolan/internal/config"
	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/source/gatewayapi"
	"github.com/c1emon/portolan/internal/store"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if e := run(ctx, os.Args[1:]); e != nil && !errors.Is(e, context.Canceled) {
		log.Print(e)
		os.Exit(1)
	}
}
func run(ctx context.Context, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: portolan agent|controller CONFIG, plan, apply|adopt CONFIRMATION, transfer ENTRY FROM TO")
	}
	switch args[0] {
	case "agent", "controller":
		if len(args) != 2 {
			return fmt.Errorf("expected config path")
		}
		if args[0] == "agent" {
			return runAgent(ctx, args[1])
		}
		return serve(ctx, args[1])
	case "plan", "apply", "adopt", "transfer":
		return client(ctx, args)
	}
	return fmt.Errorf("unknown command")
}
func runAgent(ctx context.Context, path string) error {
	var current config.Agent
	if e := config.Read(path, &current); e != nil {
		return e
	}
	db, e := store.Open(current.Database)
	if e != nil {
		return e
	}
	defer db.Close()
	prepare := func(c config.Agent) (func(context.Context) error, error) {
		if !config.SafeURL(c.Controller) || c.Source == "" {
			return nil, fmt.Errorf("invalid agent connection")
		}
		token, e := config.Secret(c.CredentialRef)
		if e != nil {
			return nil, e
		}
		rules := clientcmd.NewDefaultClientConfigLoadingRules()
		rules.ExplicitPath = c.Kubeconfig
		k, e := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
		if e != nil {
			return nil, e
		}
		core, e := kubernetes.NewForConfig(k)
		if e != nil {
			return nil, e
		}
		g, e := gw.NewForConfig(k)
		if e != nil {
			return nil, e
		}
		reader := gatewayapi.Reader{Core: core, Gateway: g, Source: c.Source, Namespaces: c.Namespaces}
		rep := agent.Reporter{DB: db, HTTP: config.HTTP(), Token: token, URL: c.Controller}
		if e := reader.Validate(); e != nil {
			return nil, e
		}
		return func(ctx context.Context) error {
			return reader.Watch(ctx, rep.Report, func(e error) { log.Printf("agent: %v", e) })
		}, nil
	}
	start := func(watch func(context.Context) error) (context.CancelFunc, chan error) {
		sub, stop := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- watch(sub); close(done) }()
		return stop, done
	}
	watch, e := prepare(current)
	if e != nil {
		return e
	}
	stop, done := start(watch)
	defer func() { stop(); <-done }()
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-done:
			return e
		case <-ticker.C:
		}
		var next config.Agent
		if e = config.Read(path, &next); e != nil {
			log.Print(e)
			continue
		}
		if reflect.DeepEqual(next, current) {
			continue
		}
		if next.Database != current.Database || next.Source != current.Source {
			log.Print("source and database changes require restart")
			continue
		}
		watch, e = prepare(next)
		if e != nil {
			log.Print(e)
			continue
		}
		stop()
		<-done
		stop, done = start(watch)
		current = next
	}
}
func serve(ctx context.Context, path string) error {
	var cfg config.Controller
	if e := config.Read(path, &cfg); e != nil {
		return e
	}
	host, _, e := net.SplitHostPort(cfg.Listen)
	if e != nil || (!config.Loopback(host) && (cfg.Cert == "" || cfg.Key == "")) {
		return fmt.Errorf("remote controller listener requires TLS")
	}
	db, e := store.Open(cfg.Database)
	if e != nil {
		return e
	}
	defer db.Close()
	eng, e := controller.Open(db)
	if e != nil {
		return e
	}
	api := &controller.API{Engine: eng, Wake: make(chan struct{}, 1)}
	configure := func(c config.Controller) error {
		tokens, e := c.Tokens()
		if e != nil {
			return e
		}
		ad, e := c.Adapters()
		if e != nil {
			return e
		}
		if e = eng.Configure(ctx, c.Platform, ad); e != nil {
			return e
		}
		api.SetTokens(tokens)
		return nil
	}
	if e = configure(cfg); e != nil {
		return e
	}
	srv := http.Server{Addr: cfg.Listen, Handler: api, ReadHeaderTimeout: 5 * time.Second}
	done := make(chan error, 1)
	cert, key := cfg.Cert, cfg.Key
	go func() {
		if cert != "" {
			done <- srv.ListenAndServeTLS(cert, key)
		} else {
			done <- srv.ListenAndServe()
		}
	}()
	defer srv.Close()
	sub, stop := context.WithCancel(ctx)
	defer stop()
	reload := func() {
		var next config.Controller
		if e = config.Read(path, &next); e != nil {
			log.Print(e)
		} else if !reflect.DeepEqual(cfg, next) {
			if next.Database != cfg.Database || next.Listen != cfg.Listen || next.Cert != cfg.Cert || next.Key != cfg.Key {
				log.Print("listener and database changes require restart")
			} else if e = configure(next); e != nil {
				log.Print(e)
			} else {
				cfg = next
			}
		}
	}
	reconcile := make(chan error, 1)
	go func() { reconcile <- api.Reconcile(sub, 5*time.Second, reload) }()
	select {
	case err := <-reconcile:
		return err
	case err := <-done:
		stop()
		<-reconcile
		return err
	}
}
func client(ctx context.Context, args []string) error {
	base := os.Getenv("PORTOLAN_URL")
	if !config.SafeURL(base) {
		return fmt.Errorf("set PORTOLAN_URL to the controller URL")
	}
	token, e := config.Secret("PORTOLAN_ADMIN_TOKEN")
	if e != nil {
		return e
	}
	method := "POST"
	q := controller.Request{}
	switch args[0] {
	case "plan":
		if len(args) != 1 {
			return fmt.Errorf("plan takes no arguments")
		}
		method = "GET"
	case "apply", "adopt":
		if len(args) != 2 {
			return fmt.Errorf("expected step confirmation")
		}
		q.Confirmation = args[1]
	case "transfer":
		if len(args) != 4 {
			return fmt.Errorf("expected entry, old and new source")
		}
		q.Entry, q.From, q.To = args[1], args[2], args[3]
	}
	body, _ := json.Marshal(q)
	r, e := http.NewRequestWithContext(ctx, method, base+"/"+args[0], bytes.NewReader(body))
	if e != nil {
		return e
	}
	r.Header.Set("Authorization", "Bearer "+token)
	res, e := config.HTTP().Do(r)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	_, e = io.Copy(os.Stdout, res.Body)
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("controller HTTP %d", res.StatusCode)
	}
	return e
}
