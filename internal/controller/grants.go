package controller

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
)

// The digest detects changes, the nonce prevents A -> B -> A replay.
// A withdrawn grant lives only as long as its cleanup references.
type Grant struct {
	Digest, Version string
	Active          bool
	Entry           string
	// Last authorized policy, including claims still waiting for a backend.
	// Cleanup authority remains on the individual inventory references.
	Policy string `json:",omitempty"`
}

func grantKey(source string, ref p.Ref) string {
	b, _ := json.Marshal(plan.Association{Source: source, Ref: ref})
	return string(b)
}
func grantVersion(old Grant, facts ...any) Grant {
	raw, _ := json.Marshal(facts)
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))
	if digest != old.Digest || old.Version == "" {
		old.Digest = digest
		old.Version = rand.Text()
	}
	return old
}

func evolve(next State, f plan.Platform) State {
	next = resolveCandidates(next, f)
	// Include other claimants at the same entrance and shared target.
	// Removing a temporary conflict must not revive an older approval.
	participants := map[string][]string{}
	for src, state := range next.Sources {
		for _, d := range state.Active {
			cl := plan.Claim{Source: src, Declaration: d}
			b, err := f.BindingFor(cl)
			if err != nil {
				continue
			}
			cl.EntranceID = b.Entrance
			entry := plan.Logical(cl)
			if next.PreviousOwners[entry] != "" && next.Owners[entry] != src {
				continue
			}
			name, err := f.Select(cl)
			if err != nil || f.Policies[name].Retired {
				continue
			}
			key := grantKey(src, d.Ref)
			participants[entry] = append(participants[entry], key)
			for target := range f.Policies[name].Targets {
				group := "target/" + plan.Group(target, d.Host)
				participants[group] = append(participants[group], key)
			}
		}
	}
	for _, keys := range participants {
		slices.Sort(keys)
	}
	prior := next.Grants
	grants := map[string]Grant{}
	updates := map[string]plan.Reference{}
	rejected := map[string]map[string]bool{}
	manual := map[string]string{}
	view := Engine{state: next, platform: f}
	// Issue service grants first. A dependent grant carries the direct
	// service nonce, so even an unobserved A -> B -> A invalidates approval.
	for _, dependent := range []bool{false, true} {
		for src, state := range next.Sources {
			for _, d := range state.Active {
				if d.RequireBackend != dependent {
					continue
				}
				key := grantKey(src, d.Ref)
				cl, resolveErr := view.resolvedClaim(src, d)
				name, err := f.Select(cl)
				pol := f.Policies[name]
				targets := map[string]plan.Target{}
				for id := range pol.Targets {
					targets[id] = f.Targets[id]
				}
				ref := f.Reference(cl, name)
				pending := waiting(state.Snapshot, d) || resolveErr != nil || err != nil
				entry := plan.Logical(cl)
				shared := map[string][]string{}
				for id := range targets {
					shared[id] = participants["target/"+plan.Group(id, d.Host)]
				}
				// Keep the legacy digest for allowed domains. Denial must
				// invalidate a confirmation even if the backend was already pending.
				phase := "active"
				if err == plan.ErrDomainDenied {
					phase = "domain-denied"
				}
				if dependent {
					if target, ok := view.direct(cl.EntranceID, d.CNAME); ok {
						versions := make([]string, 0, len(target.members))
						for _, member := range target.members {
							versions = append(versions, grants[grantKey(member.Source, member.Ref)].Version)
						}
						slices.Sort(versions)
						for _, version := range versions {
							phase += "/" + version
						}
					}
				}
				facts := []any{phase, ref, pol, targets, cl.Addresses, cl.Port, pending, next.PreviousOwners[entry], participants[entry], shared}
				if d.CNAME != "" {
					// A delegation can change without changing either publication's
					// policy. Include only the selected scopes, not unrelated zone changes.
					authorities := map[string][2]string{}
					for id, t := range targets {
						if t.Type == "caddy" {
							continue
						}
						owner := f.DirectDNS(id, d.Host)
						authorities["owner/"+id] = [2]string{owner, next.Scopes[owner]}
						if dependent {
							service := f.DirectDNS(id, d.CNAME)
							authorities["service/"+id] = [2]string{service, next.Scopes[service]}
						}
					}
					facts = append(facts, authorities)
				}
				g := grantVersion(prior[key], facts...)
				g.Entry = entry
				intents, invalid := f.ResolveTargets(cl, name, func(id string, _ error) {
					if rejected[key] == nil {
						rejected[key] = map[string]bool{}
					}
					rejected[key][id] = true
				})
				if (!pending || pol.Retired) && invalid == nil && (pol.Retired || len(intents) > 0) {
					updates[key] = ref
				}
				if err == nil && pol.Mode == "manual" {
					manual[key] = name
				}
				g.Active = err == nil && !pol.Retired
				if err == nil {
					g.Policy = name
				} else if err == plan.ErrDomainDenied && next.Owners[entry] == src {
					// A new default cannot supersede the frozen policy. Inventory
					// independently holds ownership through verified retirement,
					// including for older databases without a saved policy name.
					g.Active = prior[key].Active && g.Policy != "" && !f.Policies[g.Policy].Retired
				}
				grants[key] = g
			}
		}
	}
	next.Inventory = maps.Clone(next.Inventory)
	view.state.Grants = grants
	current := plan.CurrentReferences(view.planningInput())
	refresh := func(item plan.Item) plan.Item {
		item.Refs = slices.Clone(item.Refs)
		for n, r := range item.Refs {
			key := grantKey(r.Source, p.Ref{Object: r.Object, Parent: r.Parent, Host: item.Host})
			g, ok := grants[key]
			if !ok {
				// Sibling targets can retain different cleanup policies and
				// finish independently. Bind each approval to its own group.
				group := "target/" + plan.Group(item.Target, item.Host)
				id, _ := json.Marshal([]string{key, group, r.Policy})
				cleanup := string(id)
				g, ok = grants[cleanup]
				if !ok {
					entry := r.Entrance(item.Host)
					g = grantVersion(prior[cleanup], "withdrawn", f.Policies[r.Policy], next.PreviousOwners[entry], participants[entry], participants[group])
					grants[cleanup] = g
				}
			}
			// Rejected targets retain their own last valid identity. Only
			// tightening to manual is allowed without a valid replacement.
			if ref, ok := updates[key]; ok && !rejected[key][item.Target] && ref.Entrance(item.Host) == r.Entrance(item.Host) {
				item.Refs[n] = ref
			} else if name := manual[key]; name != "" {
				item.Refs[n].Policy = name
			}
			item.Refs[n].Version = g.Version
		}
		return item
	}
	for k, item := range next.Inventory {
		if item.Type == "SNI" {
			// Capture the outgoing association before shared references are
			// reassigned. It is a cleanup condition, never a forwarding grant.
			var replacements []plan.Reference
			consider := func(old plan.Reference, existing bool) {
				key := grantKey(old.Source, p.Ref{Host: item.Host, Object: old.Object, Parent: old.Parent})
				g, active := grants[key]
				if !active || next.PreviousOwners[g.Entry] != "" && next.Owners[g.Entry] != old.Source {
					return
				}
				ref, ok := updates[key]
				if !ok {
					ref = old
				}
				if !existing && old.CNAME == "" && ref.CNAME == "" {
					return
				}
				if ok {
					pol := f.Policies[ref.Policy]
					if _, uses := pol.Targets[item.Target]; uses || pol.Retired {
						return
					}
				}
				ref.Version = g.Version
				if !slices.Contains(replacements, ref) {
					replacements = append(replacements, ref)
				}
			}
			for _, ref := range item.Replacements {
				consider(ref, true)
			}
			for _, ref := range item.Refs {
				consider(ref, false)
			}
			item.Replacements = replacements
		}
		if refs := current[k]; len(refs) > 0 {
			item.Refs = refs
		}
		next.Inventory[k] = refresh(item)
	}
	next.Migrations = maps.Clone(next.Migrations)
	for k, items := range next.Migrations {
		updated := slices.Clone(items)
		for n, item := range items {
			updated[n] = refresh(item)
		}
		next.Migrations[k] = updated
	}
	next.Grants = grants
	return next
}
func (c *Engine) commit(next State, f plan.Platform) error {
	if c.storageErr != nil {
		return c.storageErr
	}
	next = evolve(next, f)
	next.Owners = maps.Clone(next.Owners)
	next.Provisional = maps.Clone(next.Provisional)
	next.reconcileOwnership(f)
	c.storageErr = c.db.Save("controller", next)
	if c.storageErr == nil {
		c.state = next
		c.inputs++
		c.revision++
	}
	return c.storageErr
}

// Releasing an owner can make a direct service visible to inherited
// aliases. Recheck their backend grants before persisting the receipt.
func (s *State) reconcileOwnership(f plan.Platform) bool {
	if !s.reconcileOwners() {
		return false
	}
	*s = evolve(*s, f)
	s.reconcileOwners()
	return true
}

// Called in the same transaction as intent, receipt or reference release.
// Explicit transfers are durable even without any remaining inventory.
func (s *State) reconcileOwners() bool {
	released := false
	held := map[string]bool{}
	for _, item := range s.Inventory {
		if item.Confirmed == nil && item.RemoteID == "" && item.PendingWrite == nil && (item.Last.Status == pub.Rejected || item.Last.Status == pub.Conflict) {
			continue
		}
		for _, ref := range item.Refs {
			entry := ref.Entrance(item.Host)
			held[entry] = true
			if s.PreviousOwners[entry] != "" {
				continue
			}
			if s.Owners[entry] == "" {
				s.Owners[entry] = ref.Source
				s.Provisional[entry] = true
			}
			if item.Confirmed != nil || item.Last.Status == pub.Verified {
				delete(s.Provisional, entry)
			}
		}
	}
	for _, g := range s.Grants {
		if g.Active && s.Owners[g.Entry] != "" && !s.Provisional[g.Entry] {
			held[g.Entry] = true
		}
	}
	for entry := range s.Owners {
		if !held[entry] && s.PreviousOwners[entry] == "" {
			released = true
			delete(s.Owners, entry)
			delete(s.Provisional, entry)
		}
	}
	return released
}
