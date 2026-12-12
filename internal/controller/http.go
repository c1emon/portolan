package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
)

type API struct {
	Engine *Engine
	Wake   chan struct{}
	mu     sync.RWMutex
	tokens map[string]string
}

func (a *API) SetTokens(m map[string]string) { a.mu.Lock(); defer a.mu.Unlock(); a.tokens = m }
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
}

func output(r plan.Report) Output {
	o := Output{r, map[string]string{}}
	for _, s := range r.Steps {
		key := s.Key()
		if s.RRset != "" {
			key = s.RRset
		}
		if s.Scope != "" && !dependencies(s, r) {
			continue
		}
		if s.Action == "adopt" && s.MemberID != "" && s.Want != nil {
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
	a.mu.RLock()
	id := a.tokens[token]
	a.mu.RUnlock()
	if !ok || id == "" {
		http.Error(w, "unauthorized", 401)
		return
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
		if !decode(&s) {
			return
		}
		if id != s.Source {
			http.Error(w, "source binding mismatch", http.StatusForbidden)
			return
		}
		if e := a.Engine.Accept(id, s); e != nil {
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
	if r.URL.Path == "/plan" && r.Method == "GET" {
		_ = json.NewEncoder(w).Encode(output(a.Engine.Plan(r.Context())))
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
	var err error
	switch r.URL.Path {
	case "/apply":
		if q.Confirmation == "" {
			http.Error(w, "confirmed step required", 400)
			return
		}
		var result plan.Report
		result, err = a.Engine.Run(r.Context(), q.Confirmation)
		if err == nil {
			_ = json.NewEncoder(w).Encode(output(result))
			return
		}
	case "/adopt":
		err = a.Engine.Adopt(r.Context(), q.Confirmation)
	case "/transfer":
		err = a.Engine.Transfer(r.Context(), q.Entry, q.From, q.To)
	default:
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), 409)
		return
	}
	a.Notify()
	w.WriteHeader(204)
}

func (a *API) Reconcile(ctx context.Context, interval time.Duration, refresh func()) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	a.Notify()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		case <-a.Wake:
		}
		if _, e := a.Engine.run(ctx, "", refresh); e != nil {
			return e
		}
	}
}
