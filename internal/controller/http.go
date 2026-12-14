package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
)

type API struct {
	Engine *Engine
	Wake   chan struct{}
}

func (a *API) Configure(ctx context.Context, f plan.Platform, ad map[string]pub.Adapter, tokens map[string]string, start bool) ([]string, error) {
	if len(tokens) == 0 {
		return nil, errors.New("missing identities")
	}
	return a.Engine.configure(ctx, f, ad, start, tokens)
}

type principalKey struct{}
type principal struct{ token, id string }

var errRevoked = errors.New("authorization revoked")

func (c *Engine) allowed(ctx context.Context) bool {
	who, ok := ctx.Value(principalKey{}).(principal)
	return ctx.Err() == nil && (!ok || c.tokens[who.token] == who.id)
}
func (a *API) Notify() {
	select {
	case a.Wake <- struct{}{}:
	default:
	}
}

type Request struct{ Confirmation, Entry, From, To string }
type Output struct {
	plan.Report
	Confirmations map[string]string
	Confirmation  string `json:",omitempty"`
}

func output(r plan.Report) Output {
	o := Output{Report: r, Confirmations: map[string]string{}}
	for _, s := range r.Steps {
		key := s.Key()
		if s.RRset != "" {
			key = s.RRset
		}
		if !dependencies(s, r) {
			continue
		}
		if s.Action == "resolve-unowned" || s.Action == "confirm-delete" {
			key += "/" + s.Action
		} else if s.Action == "adopt" && s.MemberID != "" && s.Want != nil {
			key += "/adopt/" + s.MemberID
		} else if !executable(s.Action) || !dependencies(s, r) {
			continue
		}
		o.Confirmations[key] = Confirmation(s)
	}
	return o
}
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	a.Engine.mu.Lock()
	id := a.Engine.tokens[token]
	a.Engine.mu.Unlock()
	if !ok || id == "" {
		http.Error(w, "unauthorized", 401)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), principalKey{}, principal{token, id}))
	stillAuthorized := func() bool {
		a.Engine.mu.Lock()
		valid := a.Engine.allowed(r.Context())
		a.Engine.mu.Unlock()
		if !valid {
			http.Error(w, "authorization revoked", http.StatusForbidden)
		}
		return valid
	}
	decode := func(v any) bool {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20))
		dec.DisallowUnknownFields()
		if dec.Decode(v) != nil || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "invalid request", 400)
			return false
		}
		return true
	}
	if r.URL.Path == "/snapshot" && r.Method == "POST" {
		if id == "@admin" {
			http.Error(w, "source identity required", 403)
			return
		}
		var s p.Snapshot
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
		if err != nil {
			http.Error(w, "invalid request", 400)
			return
		}
		if err := p.DecodeSnapshot(raw, &s); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if id != s.Source {
			http.Error(w, "source binding mismatch", http.StatusForbidden)
			return
		}
		if e := a.Engine.accept(r.Context(), id, s); e != nil {
			if errors.Is(e, errRevoked) {
				http.Error(w, "authorization revoked", 403)
				return
			}
			http.Error(w, e.Error(), 409)
			return
		}
		a.Notify()
		w.WriteHeader(204)
		return
	}
	if id != "@admin" {
		http.Error(w, "administrator required", 403)
		return
	}
	if r.Method == "GET" {
		switch r.URL.Path {
		case "/status", "/status/sources", "/status/targets", "/status/failures":
			section := strings.TrimPrefix(r.URL.Path, "/status/")
			if section == "/status" {
				section = "overview"
			}
			a.Engine.mu.Lock()
			if !a.Engine.allowed(r.Context()) {
				a.Engine.mu.Unlock()
				http.Error(w, "authorization revoked", 403)
				return
			}
			result := a.Engine.status(section)
			a.Engine.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(result)
			return
		}
	}
	if r.URL.Path == "/plan" && r.Method == "GET" {
		report := a.Engine.Plan(r.Context())
		if stillAuthorized() {
			_ = json.NewEncoder(w).Encode(output(report))
		}
		return
	}
	if r.Method != "POST" {
		http.Error(w, "unsupported operation", 405)
		return
	}
	var q Request
	if !decode(&q) {
		return
	}
	if !stillAuthorized() {
		return
	}
	if r.URL.Path == "/transfer" {
		if err := a.Engine.Transfer(r.Context(), q.Entry, q.From, q.To); err != nil {
			http.Error(w, "transfer rejected", 409)
			return
		}
		a.Notify()
		w.WriteHeader(204)
		return
	}
	if q.Confirmation == "" {
		http.Error(w, "confirmed step required", 400)
		return
	}
	var err error
	var result plan.Report
	selected := new(plan.Receipt)
	switch r.URL.Path {
	case "/apply":
		result, err = a.Engine.Run(r.Context(), q.Confirmation)
		if result.Receipt != nil {
			selected = result.Receipt
		}
	case "/adopt":
		err = a.Engine.adopt(r.Context(), q.Confirmation, selected)
	case "/resolve-unowned":
		err = a.Engine.resolveUnowned(r.Context(), q.Confirmation, selected)
	default:
		http.NotFound(w, r)
		return
	}
	if errors.Is(err, errRevoked) {
		http.Error(w, "authorization revoked", http.StatusForbidden)
		return
	}
	if !stillAuthorized() {
		return
	}
	if r.URL.Path != "/apply" {
		result = a.Engine.Plan(r.Context())
		if !stillAuthorized() {
			return
		}
	}
	status := 200
	if err != nil {
		var failure executionError
		switch {
		case errors.As(err, &failure):
			selected = failure.Receipt
			switch selected.Result.Status {
			case pub.Rejected:
				selected.Result.Reason = "target rejected mutation"
				status = 502
			case pub.Conflict:
				status = 409
			default:
				status = 503
			}
		default:
			status = 409
			selected.Result = pub.Result{Status: pub.Conflict, Reason: "confirmation expired or blocked"}
			a.Engine.mu.Lock()
			failed := a.Engine.storageErr != nil
			a.Engine.mu.Unlock()
			if failed {
				status = 500
				selected.Result = pub.Result{Status: pub.Unknown, Reason: "persistent state unavailable"}
			}
		}
	} else if r.URL.Path != "/apply" {
		a.Notify()
	}
	if selected.Result.Reason == "" && status != 200 {
		switch selected.Result.Status {
		case pub.Rejected:
			selected.Result.Reason = "target rejected mutation"
		case pub.Conflict:
			selected.Result.Reason = "ownership verification failed"
		default:
			selected.Result.Reason = "remote receipt unavailable"
		}
	}
	result.Receipt = selected
	out := output(result)
	out.Confirmation = q.Confirmation
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(out)
}

func (a *API) Reconcile(ctx context.Context, interval time.Duration, refresh func()) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	a.Notify()
	var done chan error
	var wake chan struct{}
	pending := false
	for {
		select {
		case <-ctx.Done():
			if done != nil {
				<-done
			}
			return ctx.Err()
		case err := <-done:
			done = nil
			if err != nil {
				return err
			}
			if !pending {
				continue
			}
			pending = false
		case <-ticker.C:
		case <-a.Wake:
		}
		if refresh != nil {
			refresh()
		}
		if done != nil {
			pending = true
			select {
			case wake <- struct{}{}:
			default:
			}
			continue
		}
		done = make(chan error, 1)
		wake = make(chan struct{}, 1)
		go func(ch chan error, w <-chan struct{}) { _, err := a.Engine.run(ctx, "", w); ch <- err }(done, wake)
	}
}
