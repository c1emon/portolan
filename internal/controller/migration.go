package controller

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/c1emon/portolan/internal/plan"
)

// migrateEntrances changes local ownership evidence together. Work on copies:
// ambiguity (including two old publications converging on one key) must leave
// both the stored state and the currently running configuration intact.
func migrateEntrances(state State, f plan.Platform) (State, bool, error) {
	type bindingKey struct{ gateway, listener string }
	entrances := map[bindingKey]string{}
	ambiguous := map[bindingKey]bool{}
	hasExplicit := false
	for _, b := range f.Bindings {
		if b.Entrance != "" {
			hasExplicit = true
		}
		if b.Gateway == "" {
			continue
		}
		key := bindingKey{b.Gateway, b.Listener}
		if previous, ok := entrances[key]; ok && previous != b.Entrance {
			ambiguous[key] = true
		}
		entrances[key] = b.Entrance
	}
	if !hasExplicit {
		return state, false, nil
	}
	seen := map[string]string{}
	changed := false
	move := func(key, host, source string, binding bindingKey) (string, string, error) {
		to := key
		id := ""
		if binding.gateway != "" {
			candidate, ok := entrances[binding]
			if ambiguous[binding] || !ok {
				return "", "", fmt.Errorf("cannot uniquely map legacy entrance %s for source %s", key, source)
			}
			if candidate != "" {
				id = candidate
				to = (plan.Reference{EntranceID: id}).Entrance(host)
			}
		}
		if other, ok := seen[to]; ok && other != key {
			return "", "", fmt.Errorf("entrance migration collision at %s", to)
		}
		seen[to] = key
		changed = changed || key != to
		return to, id, nil
	}
	owners := func(input map[string]string) (map[string]string, error) {
		result := make(map[string]string, len(input))
		for key, source := range input {
			prefix, host, ok := splitLast(key)
			if !ok {
				return nil, fmt.Errorf("invalid stored ownership key")
			}
			gateway, listener, legacy := splitLast(prefix)
			b := bindingKey{}
			if legacy {
				b = bindingKey{gateway, listener}
			}
			to, _, err := move(key, host, source, b)
			if err != nil {
				return nil, err
			}
			result[to] = source
		}
		return result, nil
	}
	item := func(i plan.Item) (plan.Item, error) {
		i.Refs = slices.Clone(i.Refs)
		for n, r := range i.Refs {
			b := bindingKey{}
			if r.EntranceID == "" {
				b = bindingKey{r.Gateway, r.Listener}
			}
			_, id, err := move(r.Entrance(i.Host), i.Host, r.Source, b)
			if err != nil {
				return i, err
			}
			if id != "" {
				i.Refs[n].EntranceID = id
			}
		}
		return i, nil
	}

	result := state
	var err error
	if result.Owners, err = owners(state.Owners); err != nil {
		return state, false, err
	}
	if result.PreviousOwners, err = owners(state.PreviousOwners); err != nil {
		return state, false, err
	}
	result.Inventory = maps.Clone(state.Inventory)
	for k, i := range state.Inventory {
		if result.Inventory[k], err = item(i); err != nil {
			return state, false, err
		}
	}
	result.Migrations = maps.Clone(state.Migrations)
	for k, items := range state.Migrations {
		replacements := slices.Clone(items)
		for n, i := range items {
			if replacements[n], err = item(i); err != nil {
				return state, false, err
			}
		}
		result.Migrations[k] = replacements
	}
	return result, changed, nil
}

func splitLast(s string) (string, string, bool) {
	i := strings.LastIndexByte(s, '/')
	if i < 1 || i == len(s)-1 {
		return "", "", false
	}
	return s[:i], s[i+1:], true
}

// Preserve the binding that gave a tracked entrance its identity, even when
// all claims have exited and only a transfer record remains after restart.
// Removing a binding disables that source. If re-enabled, it must still use
// the same entrance while inventory, unfinished work, or transfer history
// refers to it.
func trackEntrances(state State, f plan.Platform) (map[string]string, error) {
	type association struct{ source, entrance string }
	live := map[association]bool{}
	for _, owners := range []map[string]string{state.Owners, state.PreviousOwners} {
		for key, source := range owners {
			if id, _, ok := splitLast(key); ok && !strings.Contains(id, "/") {
				live[association{source, id}] = true
			}
		}
	}
	track := func(i plan.Item) {
		for _, ref := range i.Refs {
			live[association{ref.Source, ref.EntranceID}] = true
		}
	}
	for _, i := range state.Inventory {
		track(i)
	}
	for _, items := range state.Migrations {
		for _, i := range items {
			track(i)
		}
	}
	next := map[string]string{}
	for key, id := range state.EntranceBindings {
		source, _, _ := strings.Cut(key, "/")
		if live[association{source, id}] {
			next[key] = id
		}
	}
	for _, b := range f.Bindings {
		key := strings.Join([]string{b.Source, b.Gateway, b.Listener}, "/")
		if prior := next[key]; prior != "" && prior != b.Entrance {
			return nil, fmt.Errorf("source binding %s still owns evidence at entrance %s", key, prior)
		}
		if b.Entrance != "" {
			next[key] = b.Entrance
		}
	}
	return next, nil
}
