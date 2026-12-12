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
	strict "sigs.k8s.io/json"

	"github.com/c1emon/portolan/internal/agent"
	"github.com/c1emon/portolan/internal/config"
	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/publication"
	"github.com/c1emon/portolan/internal/publisher"
	filesource "github.com/c1emon/portolan/internal/source/file"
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
		return fmt.Errorf("usage: portolan agent|controller CONFIG, status [sources|targets|failures], plan, apply|adopt|resolve-unowned CONFIRMATION, transfer ENTRY FROM TO")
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
	case "status", "plan", "apply", "adopt", "resolve-unowned", "transfer":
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
	if _, err := (agent.Reporter{DB: db}).State(current.Source); err != nil {
		return err
	}
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	return superviseAgent(ctx, current, func() (config.Agent, error) {
		var cfg config.Agent
		err := config.Read(path, &cfg)
		return cfg, err
	}, ticker.C, func(c config.Agent) (agentSource, error) { return prepareAgent(c, db) })
}

func prepareAgent(c config.Agent, db store.DB) (agentSource, error) {
	if !config.SafeURL(c.Controller) || !publication.Host(c.Source) {
		return agentSource{}, fmt.Errorf("invalid agent connection")
	}
	token, e := config.Secret(c.CredentialRef)
	if e != nil {
		return agentSource{}, e
	}
	rep := agent.Reporter{DB: db, HTTP: config.HTTP(), Token: token, URL: c.Controller}
	if c.Provider != "nacos" && c.Nacos != nil {
		return agentSource{}, errors.New("nacos settings require the nacos provider")
	}
	switch c.Provider {
	case "nacos":
		return prepareNacos(c, rep)
	case "file":
		if c.Path == "" || c.Namespaces != nil || c.GatewayBackends != nil || c.Kubeconfig != "" {
			return agentSource{}, fmt.Errorf("file provider requires a path and file-specific settings")
		}
		interval, err := c.PollInterval()
		if err != nil {
			return agentSource{}, err
		}
		reader := filesource.Reader{Source: c.Source, Path: c.Path, Interval: interval}
		return agentSource{watch: reader.Watch, report: rep.ReportVersion}, nil
	case "", "gateway-api":
		if c.Path != "" || c.PollSeconds != nil {
			return agentSource{}, fmt.Errorf("path and pollSeconds require the file provider")
		}
	default:
		return agentSource{}, fmt.Errorf("unknown agent provider")
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = c.Kubeconfig
	k, e := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if e != nil {
		return agentSource{}, e
	}
	core, e := kubernetes.NewForConfig(k)
	if e != nil {
		return agentSource{}, e
	}
	g, e := gw.NewForConfig(k)
	if e != nil {
		return agentSource{}, e
	}
	reader := gatewayapi.Reader{Core: core, Gateway: g, Source: c.Source, Namespaces: c.Namespaces, GatewayBackends: c.GatewayBackends}

	if e := reader.Validate(); e != nil {
		return agentSource{}, e
	}
	return agentSource{watch: reader.Watch, report: rep.ReportVersion}, nil
}

type snapshotReporter = func(context.Context, publication.Snapshot) (uint64, error)
type agentSource struct {
	nacos  *nacosSource
	watch  func(context.Context, func(context.Context, publication.Snapshot) error, func(error)) error
	report snapshotReporter
}

var errSourceReplaced = errors.New("source configuration replaced")

type watchingAgent struct {
	config config.Agent
	source agentSource
	stop   func(error)
}

// Keep the active scope reporting until a candidate produces a complete snapshot.
// Only this supervisor reports snapshots, so the two watchers never race source versions.
func superviseAgent(ctx context.Context, initial config.Agent, readConfig func() (config.Agent, error), ticks <-chan time.Time, prepare func(config.Agent) (agentSource, error)) error {
	type event struct {
		sender   *watchingAgent
		snapshot publication.Snapshot
		attempt  pollAttempt
		err      error
	}
	events := make(chan event)
	diagnostics := &pollDiagnostics{}
	start := func(cfg config.Agent) (*watchingAgent, error) {
		source, err := prepare(cfg)
		if err != nil {
			return nil, err
		}
		sub, cancel := context.WithCancelCause(ctx)
		done := make(chan struct{})
		if source.nacos != nil {
			diagnostics.restore(source.nacos.state)
		}
		w := &watchingAgent{config: cfg, source: source, stop: func(cause error) { cancel(cause); <-done }}
		go func() {
			defer close(done)
			send := func(value event) error {
				select {
				case events <- value:
					return nil
				case <-sub.Done():
					return sub.Err()
				}
			}
			var err error
			if source.nacos != nil {
				err = source.nacos.watch(sub, diagnostics, func(s publication.Snapshot, a pollAttempt) error {
					return send(event{sender: w, snapshot: s, attempt: a})
				})
			} else {
				err = source.watch(sub, func(_ context.Context, s publication.Snapshot) error { return send(event{sender: w, snapshot: s}) }, func(err error) { log.Printf("agent: %v", err) })
			}
			if err != nil && sub.Err() == nil {
				_ = send(event{sender: w, err: err})
			}
		}()
		return w, nil
	}
	active, err := start(initial)
	if err != nil {
		return err
	}
	var candidate *watchingAgent
	defer func() {
		active.stop(nil)
		if candidate != nil {
			candidate.stop(nil)
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticks:
			next, err := readConfig()
			if err != nil {
				log.Print(err)
			}
			if candidate != nil && (err != nil || !reflect.DeepEqual(next, candidate.config)) {
				candidate.stop(errSourceReplaced)
				candidate = nil
			}
			if err != nil || candidate != nil || reflect.DeepEqual(next, active.config) {
				continue
			}
			if next.Database != active.config.Database || next.Source != active.config.Source {
				log.Print("source and database changes require restart")
				continue
			}
			candidate, err = start(next)
			if err != nil {
				log.Print(err)
			}
		case message := <-events:
			if message.err != nil {
				if message.sender == active {
					return message.err
				}
				log.Print(message.err)
				candidate.stop(nil)
				candidate = nil
				continue
			}
			report := func() error {
				version, err := message.sender.source.report(ctx, message.snapshot)
				if message.attempt.round != 0 {
					diagnostics.report(message.attempt, version, err)
				} else {
					state := agent.ReportState{Attempted: version}
					if err == nil || errors.Is(err, agent.ErrConfirmationPersistence) {
						state.Confirmed = version
					}
					diagnostics.restore(state)
				}
				return err
			}
			if message.sender == candidate {
				// Configuration can be replaced while initial cache synchronization is pending.
				next, err := readConfig()
				if err != nil || !reflect.DeepEqual(next, candidate.config) {
					if message.sender.source.nacos != nil {
						diagnostics.finish(message.attempt, "report", "superseded", "candidate configuration replaced", 0, false)
					}
					if err != nil {
						log.Printf("agent candidate configuration: %v", err)
					}
					candidate.stop(errSourceReplaced)
					candidate = nil
					continue
				}
				if err := report(); err != nil {
					if message.attempt.round == 0 {
						log.Printf("agent candidate: %v", err)
					}
					if errors.Is(err, agent.ErrNotAccepted) {
						continue
					}
					// The Controller may already have accepted the candidate's
					// durable version. Only that scope may publish its successor.
				}
				active.stop(errSourceReplaced)
				active = candidate
				candidate = nil
				continue
			}
			if err := report(); err != nil && message.attempt.round == 0 {
				log.Printf("agent: %v", err)
			}
		}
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
	configure := func(c config.Controller, startup bool) ([]string, error) {
		tokens, err := c.Tokens()
		if err != nil {
			if !startup {
				eng.ConfigRejected(true)
			}
			return nil, err
		}
		ad, err := c.Adapters()
		if err != nil {
			if !startup {
				eng.ConfigRejected(true)
			}
			return nil, err
		}
		return api.Configure(ctx, c.Platform, ad, tokens, startup)
	}
	offline, e := configure(cfg, true)
	if e != nil {
		return e
	}
	if len(offline) > 0 {
		log.Printf("awaiting target identity: %v", offline)
	}
	const interval = 5 * time.Second
	var lastReloadError string
	reportReload := func(err error) {
		if err.Error() != lastReloadError {
			lastReloadError = err.Error()
			log.Print(err)
		}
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
		if err := config.Read(path, &next); err != nil {
			eng.ConfigRejected(true)
			reportReload(err)
		} else if reflect.DeepEqual(cfg, next) {
			eng.ConfigRejected(false)
			lastReloadError = ""
		} else {
			if next.Database != cfg.Database || next.Listen != cfg.Listen || next.Cert != cfg.Cert || next.Key != cfg.Key {
				eng.ConfigRejected(true)
				reportReload(errors.New("listener and database changes require restart"))
			} else if remaining, err := configure(next, false); err != nil {
				reportReload(err)
			} else {
				lastReloadError = ""
				offline = remaining
				cfg = next
			}
		}
		if len(offline) > 0 && eng.RetryDue(offline) {
			remaining, err := configure(cfg, true)
			if err != nil {
				log.Print(err)
			} else {
				offline = remaining
			}
		}
	}
	reconcile := make(chan error, 1)
	go func() { reconcile <- api.Reconcile(sub, interval, reload) }()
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
	path := args[0]
	section := "overview"
	switch args[0] {
	case "status":
		method = "GET"
		if len(args) == 2 && (args[1] == "sources" || args[1] == "targets" || args[1] == "failures") {
			section = args[1]
			path += "/" + section
		} else if len(args) != 1 {
			return errors.New("expected status [sources|targets|failures]")
		}
	case "plan":
		if len(args) != 1 {
			return fmt.Errorf("plan takes no arguments")
		}
		method = "GET"
	case "apply", "adopt", "resolve-unowned":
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
	r, e := http.NewRequestWithContext(ctx, method, base+"/"+path, bytes.NewReader(body))
	if e != nil {
		return e
	}
	r.Header.Set("Authorization", "Bearer "+token)
	res, e := config.HTTP().Do(r)
	if e != nil {
		return e
	}
	defer res.Body.Close()
	if args[0] == "transfer" {
		if res.StatusCode != 204 {
			return fmt.Errorf("transfer HTTP %d", res.StatusCode)
		}
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 32<<20+1))
	if err != nil || len(raw) > 32<<20 {
		return errors.New("incomplete controller response")
	}
	if args[0] == "status" {
		var out controller.Status
		if issues, err := strict.UnmarshalStrict(raw, &out); res.StatusCode != 200 || err != nil || len(issues) != 0 || out.Section != section || section == "overview" && out.Overview == nil || section == "sources" && out.Sources == nil || section == "targets" && out.Targets == nil || section == "failures" && out.Failures == nil {
			return fmt.Errorf("invalid status response (HTTP %d)", res.StatusCode)
		}
		return json.NewEncoder(os.Stdout).Encode(out)
	}
	var out controller.Output
	if issues, err := strict.UnmarshalStrict(raw, &out); err != nil || len(issues) != 0 || out.Confirmations == nil {
		return fmt.Errorf("invalid controller response (HTTP %d)", res.StatusCode)
	}
	if args[0] == "plan" {
		if res.StatusCode != 200 {
			return fmt.Errorf("plan HTTP %d", res.StatusCode)
		}
		return json.NewEncoder(os.Stdout).Encode(out)
	}
	rcp := out.Receipt
	if rcp == nil || out.Confirmation != q.Confirmation {
		return fmt.Errorf("missing or mismatched receipt (HTTP %d)", res.StatusCode)
	}
	result := rcp.Result
	if result.Status != publisher.Verified || res.StatusCode != 200 {
		switch result.Status {
		case publisher.Rejected, publisher.Unknown, publisher.Written, publisher.Conflict:
			reason := "operation incomplete"
			switch result.Reason {
			case "confirmation expired or blocked", "authorization revoked", "persistent state unavailable", "readback pending", "readback identity unavailable", "expected state or ownership unverified", "confirmation expired during preflight", "target rejected mutation", "ownership verification failed", "remote receipt unavailable":
				reason = result.Reason
			}
			return fmt.Errorf("%s HTTP %d: %s: %s", args[0], res.StatusCode, result.Status, reason)
		default:
			return fmt.Errorf("invalid execution result (HTTP %d)", res.StatusCode)
		}
	}
	valid := rcp.Action == args[0] && args[0] != "apply"
	if args[0] == "apply" {
		switch rcp.Action {
		case "create", "delete", "update", "forget":
			valid = true
		}
	}
	if !valid || rcp.Step == "" {
		return errors.New("invalid selected step")
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}
