// Package docker observes a single Engine through a read-only proxy.
package docker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/c1emon/portolan/internal/config"
	strict "sigs.k8s.io/json"
)

type Reader struct {
	Settings        config.Docker
	Interval, Grace time.Duration
	client          *http.Client
	baseURL         string
	timeout, retry  time.Duration
}

func New(a config.Agent) (*Reader, error) {
	d, g, err := a.DockerSettings()
	if err != nil {
		return nil, err
	}
	i, err := a.PollInterval()
	if err != nil {
		return nil, err
	}
	return &Reader{Settings: d, Grace: g, Interval: i, timeout: 15 * time.Second, retry: 2 * time.Second,
		baseURL: strings.Replace(d.Endpoint, "tcp://", "http://", 1) + "/v1.44/",
		client:  &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 15 * time.Second, IdleConnTimeout: time.Minute}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

type Container struct {
	ID     string `json:"Id"`
	Names  []string
	Labels map[string]string
}
type Observation struct {
	Engine     string
	Containers []Container
	Err        error
}

var errRead = errors.New("docker proxy read failed")
var ErrEngine = errors.New("docker engine identity unavailable or changed")

func (r *Reader) get(ctx context.Context, path string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", r.baseURL+path, nil)
	if err != nil {
		return nil, errRead
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, errRead
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		return nil, errRead
	}
	return resp.Body, nil
}

func (r *Reader) read(ctx context.Context, path string, out any) error {
	body, err := r.get(ctx, path)
	if err != nil {
		return err
	}
	defer body.Close()
	const limit = 64 << 20
	raw, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil || len(raw) > limit || !utf8.Valid(raw) {
		return errRead
	}
	if errs, err := strict.UnmarshalStrict(raw, out, strict.DisallowDuplicateFields); err != nil || len(errs) > 0 {
		return errRead
	}
	return nil
}

func (r *Reader) identity(ctx context.Context) string {
	var info struct{ ID string }
	if r.read(ctx, "info", &info) != nil || strings.TrimSpace(info.ID) != info.ID {
		return ""
	}
	return info.ID
}

// ConfirmEngine checks a candidate again after waiting for the supervisor.
func (r *Reader) ConfirmEngine(ctx context.Context, id string) bool {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	return id != "" && r.identity(ctx) == id
}

func (r *Reader) Scan(ctx context.Context) Observation {
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	id := r.identity(ctx)
	if id == "" {
		return Observation{Err: ErrEngine}
	}
	var list []Container
	if r.read(ctx, "containers/json?all=1", &list) != nil || list == nil {
		return Observation{Err: errRead}
	}
	if r.identity(ctx) != id {
		return Observation{Err: ErrEngine}
	}
	seen := map[string]bool{}
	for _, c := range list {
		if c.ID == "" || seen[c.ID] || len(c.Names) == 0 || c.Labels == nil {
			return Observation{Err: errRead}
		}
		seen[c.ID] = true
		for k := range c.Labels {
			if !strings.HasPrefix(k, "portolan.") && !strings.HasPrefix(k, "com.docker.compose.") && !strings.HasPrefix(strings.ToLower(k), "traefik.") {
				delete(c.Labels, k)
			}
		}
	}
	return Observation{Engine: id, Containers: list}
}

func (r *Reader) events(ctx context.Context, wake func()) {
	disconnected := false
	for ctx.Err() == nil {
		body, err := r.get(ctx, "events?filters=%7B%22type%22%3A%5B%22container%22%5D%7D")
		if err == nil {
			disconnected = false
			wake() // close the gap between the last list and stream subscription
			decoder := json.NewDecoder(body)
			for decoder.Decode(&struct{}{}) == nil {
				wake()
			}
			body.Close()
		}
		if !disconnected && ctx.Err() == nil {
			log.Print("docker event stream interrupted, reconnecting")
			disconnected = true
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(r.retry):
		}
	}
}

// Watch captures the supervisor generation before each scan and waits for
// its decision before starting another scan.
func (r *Reader) Watch(ctx context.Context, generation func() uint64, submit func(uint64, Observation)) {
	ctx, cancel := context.WithCancel(ctx)
	pending := make(chan struct{}, 1)
	wake := func() {
		select {
		case pending <- struct{}{}:
		default:
		}
	}
	done := make(chan struct{})
	go func() { defer close(done); r.events(ctx, wake) }()
	defer func() { cancel(); <-done; r.client.CloseIdleConnections() }()
	ticker := time.NewTicker(r.Interval)
	defer ticker.Stop()
	wake()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-pending:
		}
		gen := generation()
		obs := r.Scan(ctx)
		if ctx.Err() == nil {
			submit(gen, obs)
		}
	}
}
