package main

import (
	"bytes"
	"context"
	"crypto/tls"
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
	"slices"
	"sync/atomic"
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
	"github.com/c1emon/portolan/internal/source/docker"
	filesource "github.com/c1emon/portolan/internal/source/file"
	"github.com/c1emon/portolan/internal/source/gatewayapi"
	"github.com/c1emon/portolan/internal/store"
)

var version = "dev"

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
		return fmt.Errorf("usage: portolan version, agent|controller CONFIG, status [sources|targets|failures], plan, apply|adopt|resolve-unowned CONFIRMATION, transfer ENTRY FROM TO")
	}
	switch args[0] {
	case "version":
		if len(args) != 1 {
			return errors.New("usage: portolan version")
		}
		_, err := fmt.Println("portolan", version)
		return err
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
	if c.Provider != "docker" && db.DB != nil {
		if exists, err := docker.HasCheckpoint(db); err != nil || exists {
			return agentSource{}, errors.New("database reserved for stateful provider")
		}
	}
	if c.Docker != nil && c.Provider != "docker" {
		return agentSource{}, errors.New("docker settings require the docker provider")
	}
	if c.Provider != "nacos" && c.Nacos != nil {
		return agentSource{}, errors.New("nacos settings require the nacos provider")
	}
	switch c.Provider {
	case "docker":
		reader, err := docker.New(c)
		if err != nil {
			return agentSource{}, err
		}
		base, err := docker.Open(rep, c.Source)
		if err != nil {
			return agentSource{}, err
		}
		return agentSource{docker: reader, reporter: rep, baseline: base}, nil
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
	docker   *docker.Reader
	reporter agent.Reporter
	baseline docker.State
	nacos    *nacosSource
	watch    func(context.Context, func(context.Context, publication.Snapshot) error, func(error)) error
	report   snapshotReporter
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
		generation  uint64
		observation docker.Observation
		observedAt  time.Time
		ack         chan struct{}
		sender      *watchingAgent
		snapshot    publication.Snapshot
		attempt     pollAttempt
		err         error
	}
	events := make(chan event)
	var generation atomic.Uint64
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
			if source.docker != nil {
				source.docker.Watch(sub, generation.Load, func(g uint64, o docker.Observation) {
					ack := make(chan struct{})
					if send(event{sender: w, generation: g, observation: o, observedAt: time.Now(), ack: ack}) != nil {
						return
					}
					select {
					case <-ack:
					case <-sub.Done():
					}
				})
			} else if source.nacos != nil {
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
	session := docker.Session{Base: active.source.baseline}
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
			if (next.Provider == "docker") != (active.config.Provider == "docker") {
				log.Print("docker requires an independent source and database")
				continue
			}
			candidate, err = start(next)
			if err != nil {
				log.Print(err)
			} else if active.source.docker != nil && session.Base.Engine == "" {
				// No observation has ever been committed. A bad initial
				// endpoint must not prevent fixing it by reloading.
				active.stop(errSourceReplaced)
				active, candidate = candidate, nil
			}
		case message := <-events:
			if message.sender != active && message.sender != candidate {
				continue
			}
			if reader := message.sender.source.docker; reader != nil {
				switching := message.sender == candidate
				if switching {
					// Serialize one timeout-bounded rescan if the baseline changed.
					// Requeueing behind a busy active watcher can starve handoff.
					if message.generation != generation.Load() {
						message.observation = reader.Scan(ctx)
						message.observedAt = time.Now()
					} else if message.observation.Err == nil && !reader.ConfirmEngine(ctx, message.observation.Engine) {
						log.Printf("docker %s: %v", initial.Source, docker.ErrEngine)
						close(message.ack)
						continue
					}
					next, err := readConfig()
					if err != nil || !reflect.DeepEqual(next, candidate.config) {
						candidate.stop(errSourceReplaced)
						candidate = nil
						continue
					}
				}
				before := session.Base
				// Queue time behind a candidate decision is not observed absence.
				issues, err := session.Commit(ctx, reader, message.sender.source.reporter, message.observation, message.observedAt, switching)
				for _, issue := range issues {
					log.Printf("docker %s: %s", initial.Source, issue)
				}
				if errors.Is(err, docker.ErrState) {
					return err
				}
				if err != nil {
					log.Printf("docker %s: %v", initial.Source, err)
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if message.observation.Err != nil || errors.Is(err, docker.ErrEngine) || errors.Is(err, docker.ErrIdentity) {
					close(message.ack)
					continue
				}
				// Attempt versions can advance even when the active state did not.
				if candidate != nil && !reflect.DeepEqual(before, session.Base) {
					generation.Add(1)
				}
				if switching && !errors.Is(err, agent.ErrNotAccepted) {
					active.stop(errSourceReplaced)
					active = candidate
					candidate = nil
				}
				close(message.ack)
				continue
			}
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
	listeners, tlsConfig, e := bindController(cfg, net.Listen)
	if e != nil {
		return e
	}
	defer closeListeners(listeners)
	return serveBound(ctx, path, cfg, listeners, tlsConfig)
}

func serveBound(ctx context.Context, path string, cfg config.Controller, listeners []net.Listener, tlsConfig *tls.Config) error {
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
	configure := func(ctx context.Context, c config.Controller, startup bool) ([]string, error) {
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
	offline, e := configure(ctx, cfg, true)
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
	reload := func(ctx context.Context) {
		if ctx.Err() != nil {
			return
		}
		var next config.Controller
		if err := config.Read(path, &next); err != nil {
			eng.ConfigRejected(true)
			reportReload(err)
		} else if reflect.DeepEqual(cfg, next) {
			eng.ConfigRejected(false)
			lastReloadError = ""
		} else {
			if next.Database != cfg.Database || !slices.Equal(next.Listen, cfg.Listen) || next.Cert != cfg.Cert || next.Key != cfg.Key {
				eng.ConfigRejected(true)
				reportReload(errors.New("listener and database changes require restart"))
			} else if remaining, err := configure(ctx, next, false); err != nil {
				if ctx.Err() != nil {
					return
				}
				reportReload(err)
			} else {
				lastReloadError = ""
				offline = remaining
				cfg = next
			}
		}
		if ctx.Err() == nil && len(offline) > 0 && eng.RetryDue(offline) {
			remaining, err := configure(ctx, cfg, true)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				log.Print(err)
			} else {
				offline = remaining
			}
		}
	}
	return runListeners(ctx, listeners, tlsConfig, api, func(sub context.Context) error {
		return api.Reconcile(sub, interval, func() { reload(sub) })
	})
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
		case "create", "delete", "update", "forget", "confirm-delete", "confirm-update":
			valid = true
		}
	}
	if !valid || rcp.Step == "" {
		return errors.New("invalid selected step")
	}
	return json.NewEncoder(os.Stdout).Encode(out)
}
