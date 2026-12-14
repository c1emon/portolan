package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
)

// Configure accepts a configuration change only after all targets validate.
func (c *Engine) Configure(ctx context.Context, f plan.Platform, ad map[string]pub.Adapter) error {
	_, err := c.configure(ctx, f, ad, false, nil)
	return err
}

// StartTargets also lets independent kinds operate while the initial identity
// check is unavailable. A kind with an unverified target stays parked: without
// its scope we cannot exclude an alias for another writer of that kind.
func (c *Engine) StartTargets(ctx context.Context, f plan.Platform, ad map[string]pub.Adapter) ([]string, error) {
	return c.configure(ctx, f, ad, true, nil)
}

func (c *Engine) configure(ctx context.Context, f plan.Platform, ad map[string]pub.Adapter, starting bool, tokens map[string]string) (offline []string, failure error) {
	var rejected faultKey
	if !starting {
		defer func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			if failure == nil {
				c.candidate = nil
			} else {
				c.candidate = &rejected
			}
		}()
	}
	// Isolate the entire candidate, including nested policy and grant maps.
	raw, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	f = plan.Platform{}
	if err = json.Unmarshal(raw, &f); err != nil {
		return nil, err
	}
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
	// A retired ID cannot be reused even when the new target is offline.
	c.mu.Lock()
	for id := range f.Targets {
		if c.state.retiredTarget(id) {
			c.mu.Unlock()
			return nil, fmt.Errorf("target %q belongs to the removed oxidns publisher; use a new ID", id)
		}
	}
	expected := maps.Clone(c.state.Scopes)
	c.mu.Unlock()
	if !starting {
		for id, a := range ad {
			if c.health.blocked(keyFor(id, "", "identity", a)) {
				rejected = keyFor(id, "", "identity", a)
				return nil, fmt.Errorf("unverified target identity %s", id)
			}
		}
	}
	scopes := map[string]string{}
	bindings := map[string]string{}
	writers := map[string]string{}
	blocked := map[string]bool{}

	for id, a := range ad {
		target := f.Targets[id]
		p := c.health.identity(ctx, id, a, expected[id])
		if p.err != nil {
			rejected = keyFor(id, "", "identity", a)
		}
		if p.err == errScopeChanged {
			return nil, fmt.Errorf("target %s changed scope", id)
		}
		scope, err := p.scope, p.err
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
		if prior := writers[scope]; prior != "" {
			return nil, fmt.Errorf("overlapping target scopes %s and %s", prior, id)
		}
		writers[scope] = id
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
		updated := accepted(f, source, source.Snapshot)
		// The envelope did not change. Revalidate its records for diagnostics,
		// but only a report can promote a new or replaced declaration.
		prior := make(map[p.Ref]p.Declaration, len(source.Active))
		for _, d := range source.Active {
			prior[d.Ref] = d
		}
		for _, d := range updated.Active {
			if old, ok := prior[d.Ref]; ok && reflect.DeepEqual(old, d) {
				continue
			}
			updated.AwaitingReplay = true
			updated.Issues = append(updated.Issues, fmt.Sprintf("%s %s %s: awaiting authorized snapshot replay", id, d.Object, d.Host))
		}
		for _, d := range updated.Candidates {
			if !slices.ContainsFunc(source.Candidates, func(v p.Declaration) bool { return reflect.DeepEqual(v, d) }) {
				updated.AwaitingReplay = true
				updated.Issues = append(updated.Issues, fmt.Sprintf("%s %s: awaiting authorized snapshot replay", id, d.Host))
			}
		}
		updated.Candidates = source.Candidates
		updated.Active = source.Active
		if !reflect.DeepEqual(source, updated) {
			next.Sources[id] = updated
			changed = true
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
	next = evolve(next, f)
	for k, item := range next.Inventory {
		id := item.Target
		if (item.Last.Recovery == pub.Permission || item.Last.ReviewInput != "") && c.connections[id] != nil && active[id] != nil && keyFor(id, "", "", c.connections[id]) != keyFor(id, "", "", active[id]) {
			item.Last.Recovery = ""
			item.Last.ReviewInput = ""
			next.Inventory[k] = item
		}
	}
	next.Owners = maps.Clone(next.Owners)
	next.Provisional = maps.Clone(next.Provisional)
	next.reconcileOwnership(f)
	changed = changed || !reflect.DeepEqual(next.Sources, c.state.Sources) || !reflect.DeepEqual(next.Grants, c.state.Grants) || !reflect.DeepEqual(next.Inventory, c.state.Inventory) || !maps.Equal(next.Owners, c.state.Owners) || !maps.Equal(next.Provisional, c.state.Provisional)
	if changed {
		if c.storageErr = c.db.Save("controller", next); c.storageErr != nil {
			return nil, c.storageErr
		}
		c.state = next
	}
	// Keep accepted entrance identities isolated from candidate binding edits.
	f.Bindings = slices.Clone(f.Bindings)
	c.connections = maps.Clone(ad)
	c.platform, c.adapters = f, active
	c.configRevision++
	c.inputs++
	if tokens != nil {
		c.tokens = maps.Clone(tokens)
	}
	c.revision++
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
