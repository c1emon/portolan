package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
)

// Configure accepts a configuration change only after all targets validate.
func (c *Engine) Configure(ctx context.Context, f plan.Platform, ad map[string]pub.Adapter) error {
	_, err := c.configure(ctx, f, ad, false)
	return err
}

// StartTargets also lets independent kinds operate while the initial identity
// check is unavailable. A kind with an unverified target stays parked: without
// its scope we cannot exclude an alias for another writer of that kind.
func (c *Engine) StartTargets(ctx context.Context, f plan.Platform, ad map[string]pub.Adapter) ([]string, error) {
	return c.configure(ctx, f, ad, true)
}

func (c *Engine) configure(ctx context.Context, f plan.Platform, ad map[string]pub.Adapter, starting bool) ([]string, error) {
	caps := make(map[string][]string, len(ad))
	for id, a := range ad {
		if _, ok := f.Targets[id]; !ok {
			return nil, fmt.Errorf("unexpected target %s", id)
		}
		caps[id] = a.Types()
	}
	if err := f.Validate(caps); err != nil {
		return nil, err
	}
	scopes := map[string]string{}
	bindings := map[string]string{}
	writers := map[string]string{}
	readers := map[string]string{}
	blocked := map[string]bool{}
	var offline []string
	for id, a := range ad {
		target := f.Targets[id]
		scope, err := a.Scope(ctx)
		if err != nil || scope == "" {
			if !starting {
				if err != nil && target.Type == "rfc2136" {
					return nil, fmt.Errorf("unverified target identity %s: %w", id, err)
				}
				return nil, fmt.Errorf("unverified target identity %s", id)
			}
			blocked[target.Type] = true
			offline = append(offline, id)
			continue
		}
		scopes[id] = scope
		bindings[id] = targetBinding(target, a, scope)
		writes, reads, err := fileKeys(ctx, a)
		if err != nil {
			if !starting || !unavailable(err) {
				return nil, fmt.Errorf("cannot confirm physical scope for %s: %w", id, err)
			}
			blocked[target.Type] = true
			offline = append(offline, id)
		}
		for _, k := range append(writes, scope) {
			if prior := writers[k]; prior != "" && prior != id {
				return nil, fmt.Errorf("overlapping target scopes %s and %s", prior, id)
			}
			writers[k] = id
		}
		for _, k := range reads {
			readers[k] = id
		}
	}
	for k, r := range readers {
		if w := writers[k]; w != "" {
			return nil, fmt.Errorf("write path for %s overlaps manual rules for %s", w, r)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, item := range c.state.Inventory {
		if _, ok := ad[item.Target]; !ok {
			return nil, fmt.Errorf("retain target %s until cleanup", item.Target)
		}
	}
	for _, id := range offline {
		if prior := c.state.Bindings[id]; prior != "" && prior != targetBinding(f.Targets[id], ad[id], c.state.Scopes[id]) {
			return nil, fmt.Errorf("target %s changed management binding", id)
		}
	}
	for id, scope := range scopes {
		if previous := c.state.Scopes[id]; previous != "" && previous != scope {
			return nil, fmt.Errorf("target %s changed scope", id)
		}
		if previous := c.state.Bindings[id]; previous != "" && previous != bindings[id] {
			return nil, fmt.Errorf("target %s changed management binding", id)
		}
	}
	if c.storageErr != nil {
		return nil, c.storageErr
	}
	next, changed, err := migrateEntrances(c.state, f)
	if err != nil {
		return nil, err
	}
	next.EntranceBindings, err = trackEntrances(next, f)
	if err != nil {
		return nil, err
	}
	changed = changed || !maps.Equal(next.EntranceBindings, c.state.EntranceBindings)
	next.Scopes, next.Bindings = maps.Clone(next.Scopes), maps.Clone(next.Bindings)
	next.Sources = maps.Clone(next.Sources)
	for id, source := range next.Sources {
		if source.Snapshot.Format == p.IndependentFormat {
			updated := accepted(f, source, source.Snapshot)
			if !reflect.DeepEqual(source, updated) {
				next.Sources[id] = updated
				changed = true
			}
		}
	}
	active := make(map[string]pub.Adapter, len(scopes))
	for id, scope := range scopes {
		if blocked[f.Targets[id].Type] {
			continue
		}
		active[id] = ad[id]
		if c.state.Scopes[id] != scope || c.state.Bindings[id] != bindings[id] {
			changed = true
		}
		next.Scopes[id] = scope
		next.Bindings[id] = bindings[id]
	}
	if changed {
		if c.storageErr = c.db.Save("controller", next); c.storageErr != nil {
			return nil, c.storageErr
		}
		c.state = next
	}
	// Keep accepted entrance identities isolated from candidate binding edits.
	f.Bindings = slices.Clone(f.Bindings)
	c.platform, c.adapters = f, active
	slices.Sort(offline)
	return offline, nil
}

func targetBinding(t plan.Target, a pub.Adapter, scope string) string {
	parts := []string{t.Type, scope, t.Zone, t.View}
	if b, ok := a.(interface{ Binding() string }); ok {
		parts = append(parts, b.Binding())
	}
	return strings.Join(parts, "|")
}

func fileKeys(ctx context.Context, a pub.Adapter) (writes, reads []string, err error) {
	if b, ok := a.(interface {
		PhysicalKeys(context.Context) ([]string, error)
	}); ok {
		writes, err = b.PhysicalKeys(ctx)
		if err != nil {
			return
		}
	}
	if b, ok := a.(interface{ ReadOnlyKeys() ([]string, error) }); ok {
		reads, err = b.ReadOnlyKeys()
	}
	return
}

func unavailable(err error) bool {
	var networkError net.Error
	return errors.As(err, &networkError) || errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission)
}
