package controller

import (
	"context"
	"errors"
	"maps"
	"sync"

	pub "github.com/c1emon/portolan/internal/publisher"
)

// A round belongs to one caller. No observation survives into another Run.
type roundKey struct{}
type round struct {
	automatic bool
	only      string
	epochs    map[string]uint64
	config    uint64
	targets   map[string]*observations
}
type observations struct {
	scope  string
	err    error
	read   func(string) (pub.View, error)
	views  map[string]pub.View
	errors map[string]error
	shared bool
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
func (m *monitor) observe(ctx context.Context, id string, a pub.Adapter) *observations {
	r, _ := ctx.Value(roundKey{}).(*round)
	if r != nil && r.targets[id] != nil {
		return r.targets[id]
	}
	o := &observations{views: map[string]pub.View{}, errors: map[string]error{}}
	p := m.identity(ctx, id, a)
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
				m.record(k, pub.Rejected, pub.Retry)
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

// Run independent work first. A worker sees missing dependencies as waiting.
// Join its observations for the pass that resolves cross-target dependencies.
func (c *Engine) independent(ctx context.Context, attempted map[string]bool) error {
	c.mu.Lock()
	ids := map[string]bool{}
	for _, i := range c.state.Inventory {
		ids[i.Target] = true
	}
	for _, cl := range c.planningInput().Claims {
		if n, e := c.platform.Select(cl); e == nil {
			for id := range c.platform.Policies[n].Targets {
				ids[id] = true
			}
		}
	}
	c.syncRound(ctx)
	c.mu.Unlock()
	if len(ids) < 2 {
		return nil
	}
	parent := ctx.Value(roundKey{}).(*round)
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	var failure error
	var crash any
	for id := range ids {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() {
				if v := recover(); v != nil {
					mu.Lock()
					crash = v
					mu.Unlock()
				}
				<-slots
			}()
			child := newRound(ctx)
			cache := child.Value(roundKey{}).(*round)
			cache.only = id
			cache.automatic = true
			tried := map[string]bool{}
			_, err := c.steps(child, "", tried)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				failure = errors.Join(failure, err)
			}
			if cache.config == parent.config {
				parent.targets[id] = cache.targets[id]
				parent.epochs[id] = cache.epochs[id]
			}
			maps.Copy(attempted, tried)
		})
	}
	wg.Wait()
	if crash != nil {
		panic(crash)
	}
	return failure
}
