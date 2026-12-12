package controller

import (
	"context"
	"errors"
	"maps"

	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
)

// A round belongs to one caller. No observation survives into another Run.
type roundKey struct{}
type round struct {
	automatic bool
	local     bool
	only      string
	entrances map[string]bool
	epochs    map[string]uint64
	config    uint64
	targets   map[string]*observations
}
type observations struct {
	scope      string
	serial     uint64
	connection [32]byte
	err        error
	read       func(string) (pub.View, error)
	views      map[string]pub.View
	errors     map[string]error
	shared     bool
}

func newRound(ctx context.Context) context.Context {
	return context.WithValue(ctx, roundKey{}, &round{epochs: map[string]uint64{}, targets: map[string]*observations{}})
}
func invalidate(ctx context.Context, id, h string) {
	if r, _ := ctx.Value(roundKey{}).(*round); r != nil {
		if o := r.targets[id]; o != nil {
			if o.shared || h == "" {
				delete(r.targets, id)
			} else {
				delete(o.views, h)
				delete(o.errors, h)
			}
		}
	}
}
func (m *monitor) observe(ctx context.Context, id string, a pub.Adapter, expected string) *observations {
	r, _ := ctx.Value(roundKey{}).(*round)
	if r != nil && r.targets[id] != nil {
		return r.targets[id]
	}
	o := &observations{views: map[string]pub.View{}, errors: map[string]error{}}
	p := m.identity(ctx, id, a, expected)
	o.serial = p.serial
	o.connection = keyFor(id, "", "", a).connection
	o.scope, o.err, o.shared = p.scope, p.err, p.lookup != nil
	o.read = func(h string) (pub.View, error) {
		k := keyFor(id, h, "read", a)
		if m.blocked(k) {
			return pub.View{}, errBackoff
		}
		var v pub.View
		var err error
		if p.lookup != nil {
			v, err = p.lookup(h)
		} else {
			v, err = a.Read(ctx, h)
		}
		if ctx.Err() == nil {
			if err != nil {
				m.probeFailure(k, err)
			} else {
				m.record(k, pub.Verified, "")
			}
		}
		return v, err
	}
	if r != nil {
		r.targets[id] = o
	}
	return o
}
func (o *observations) get(h string) (pub.View, error) {
	if v, ok := o.views[h]; ok {
		return v, o.errors[h]
	}
	v, err := o.read(h)
	o.views[h], o.errors[h] = v, err
	return v, err
}

func (c *Engine) syncRound(ctx context.Context) {
	r, _ := ctx.Value(roundKey{}).(*round)
	if r == nil {
		return
	}
	for id := range r.targets {
		if r.config != c.configRevision || r.epochs[id] != c.epoch[id] {
			delete(r.targets, id)
		}
	}
	r.epochs = maps.Clone(c.epoch)
	r.config = c.configRevision
}

// Dependencies can only point from DNS to an entrance. Start all targets
// immediately, then wake just the consumers of each completed entrance.
func (c *Engine) workGraph() (map[string]map[string]bool, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	graph := map[string]map[string]bool{}
	add := func(id, dep string) {
		if graph[id] == nil {
			graph[id] = map[string]bool{}
		}
		if dep != "" {
			graph[id][dep] = true
		}
	}
	for _, i := range c.state.Inventory {
		add(i.Target, "")
	}
	for _, cl := range c.planningInput().Claims {
		if n, e := c.platform.Select(cl); e == nil {
			for id, options := range c.platform.Policies[n].Targets {
				add(id, plan.Merge(c.platform.Targets[id].Defaults, options).DependsOn)
			}
		}
	}
	return graph, c.inputs
}

type workResult struct {
	id    string
	cache *round
	tried map[string]bool
	err   error
	crash any
}

func (c *Engine) independent(ctx context.Context, attempted map[string]bool, wake <-chan struct{}) error {
	graph, inputs := c.workGraph()
	if wake == nil && len(graph) < 2 {
		return nil
	}
	parent := ctx.Value(roundKey{}).(*round)
	c.mu.Lock()
	c.syncRound(ctx)
	c.mu.Unlock()
	const limit = 8
	done := make(chan workResult, limit)
	running, queued, finished := map[string]bool{}, map[string]bool{}, map[string]bool{}
	attempts := map[string]map[string]bool{}
	var queue []string
	enqueue := func(id string) {
		if !queued[id] {
			queue = append(queue, id)
			queued[id] = true
		}
	}
	for id := range graph {
		enqueue(id)
	}
	var failure error
	var crash any
	for len(running) > 0 || len(queue) > 0 {
		if ctx.Err() != nil || failure != nil || crash != nil {
			queue = nil
			wake = nil
			if len(running) == 0 {
				break
			}
		}
		for n := 0; n < len(queue) && len(running) < limit; {
			id := queue[n]
			if running[id] {
				n++
				continue
			}
			queue = append(queue[:n], queue[n+1:]...)
			delete(queued, id)
			running[id] = true
			child := newRound(ctx)
			cache := child.Value(roundKey{}).(*round)
			cache.automatic = true
			cache.only = id
			cache.entrances = map[string]bool{}
			cache.config = parent.config
			for dep := range graph[id] {
				if finished[dep] {
					cache.entrances[dep] = true
					// Reuse an immutable entrance snapshot; the worker owns its local lookups.
					if src := parent.targets[dep]; src != nil && src.shared {
						copy := *src
						copy.views = maps.Clone(src.views)
						copy.errors = maps.Clone(src.errors)
						cache.targets[dep] = &copy
						cache.epochs[dep] = parent.epochs[dep]
					}
				}
			}
			tried := attempts[id]
			if tried == nil {
				tried = map[string]bool{}
				attempts[id] = tried
			}
			go func() {
				result := workResult{id: id, cache: cache, tried: tried}
				defer func() { result.crash = recover(); done <- result }()
				_, result.err = c.steps(child, "", tried)
			}()
		}
		select {
		case <-wake:
			previous := inputs
			graph, inputs = c.workGraph()
			for id := range graph {
				if !running[id] || previous != inputs {
					delete(attempts, id)
					delete(finished, id)
					enqueue(id)
				}
			}
		case result := <-done:
			id := result.id
			delete(running, id)
			if result.crash != nil {
				crash = result.crash
			}
			if result.err != nil {
				failure = errors.Join(failure, result.err)
			}
			if failure != nil || crash != nil || ctx.Err() != nil {
				continue
			}
			finished[id] = true
			cache := result.cache
			// A DNS worker may have refreshed an entrance while preparing
			// a mutation. Preserve the newest probe, regardless of finish order.
			if cache.config > parent.config {
				clear(parent.targets)
				parent.config = cache.config
			}
			if cache.config == parent.config {
				for target, obs := range cache.targets {
					prior := parent.targets[target]
					if prior == nil || obs.serial > prior.serial || target == id && obs.serial == prior.serial {
						parent.targets[target] = obs
						parent.epochs[target] = cache.epochs[target]
					}
				}
			}
			maps.Copy(attempted, result.tried)
			for dst, deps := range graph {
				if deps[id] {
					enqueue(dst)
				}
			}
		}
	}
	if crash != nil {
		panic(crash)
	}
	return failure
}
