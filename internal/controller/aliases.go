package controller

import (
	"fmt"
	"maps"
	"slices"

	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
)

func (s State) validateAliasRef(item plan.Item, r plan.Reference) error {
	d := p.Declaration{Ref: p.Ref{Host: item.Host}, CNAME: r.CNAME, RequireBackend: r.RequireBackend, InheritRoute: r.InheritRoute}
	if !d.ValidAlias() || r.CNAME != "" && (s.Format != p.AliasDiskFormat || s.Sources[r.Source].Snapshot.Source == "" || r.Version == "") {
		return fmt.Errorf("invalid stored alias authorization")
	}
	return nil
}

type serviceClaims struct {
	plan.Claim
	members []plan.Claim
}

// Resolve one logical service, never a chain. Identity can be authorized
// before its address is known. Keep this separate from live publisher checks.
func (c *Engine) direct(entry, host string) (serviceClaims, bool) {
	var result serviceClaims
	key := entry + "/" + host
	for src, state := range c.state.Sources {
		if c.state.PreviousOwners[key] != "" && c.state.Owners[key] != src {
			continue
		}
		for _, d := range state.Active {
			if d.Host != host {
				continue
			}
			cl := plan.Claim{Source: src, Declaration: d}
			b, err := c.platform.BindingFor(cl)
			if err != nil || b.Entrance != entry {
				continue
			}
			name, err := c.platform.Select(cl)
			if err != nil || c.platform.Policies[name].Retired {
				continue
			}
			if d.CNAME != "" || c.state.Owners[key] != "" && c.state.Owners[key] != src {
				return serviceClaims{}, false
			}
			cl.EntranceID = entry
			cl.Backend, _ = b.SelectBackend(d.Backend)
			if result.Source != "" && (result.Source != src || result.Backend != cl.Backend) {
				return serviceClaims{}, false
			}
			result.Claim = cl
			result.members = append(result.members, cl)
		}
	}
	return result, result.Source != ""
}

// Only live candidates are reconsidered without replay. A denied replacement
// leaves Active untouched, even across permission changes and restarts.
func resolveCandidates(next State, f plan.Platform) State {
	view := Engine{platform: f, state: next}
	// Evaluate every candidate against the same set of accepted services.
	next.Sources = maps.Clone(next.Sources)
	for id, s := range next.Sources {
		if len(s.Candidates) == 0 {
			continue
		}
		s.Active = slices.Clone(s.Active)
		s.Issues = slices.Clone(s.Issues)
		pending := s.Candidates
		s.Candidates = nil
		for _, d := range pending {
			cl := plan.Claim{Source: id, Declaration: d}
			b, _ := f.BindingFor(cl)
			_, err := f.Select(cl)
			if err == nil {
				target, ok := view.direct(b.Entrance, d.CNAME)
				if !ok {
					s.Candidates = append(s.Candidates, d)
					continue
				}
				_, err = b.SelectBackend(target.Backend)
			}
			if err != nil {
				s.AwaitingReplay = true
				s.Issues = append(s.Issues, fmt.Sprintf("%s %s inheritance rejected: %v", id, d.Host, err))
				continue
			}
			s.Active = slices.DeleteFunc(s.Active, func(old p.Declaration) bool { return old.Ref == d.Ref })
			s.Active = append(s.Active, d)
		}
		next.Sources[id] = s
	}
	return next
}

func (c *Engine) inherited(cl plan.Claim, b plan.Binding) (plan.Claim, error) {
	target, ok := c.direct(b.Entrance, cl.CNAME)
	if !ok {
		return cl, fmt.Errorf("waiting for direct service %s", cl.CNAME)
	}
	if _, err := b.SelectBackend(target.Backend); err != nil {
		return cl, err
	}
	resolved, err := c.resolvedClaim(target.Source, target.Declaration)
	if err != nil {
		return cl, err
	}
	cl.Backend, cl.BackendObject = resolved.Backend, resolved.BackendObject
	cl.Addresses, cl.Port = resolved.Addresses, resolved.Port
	return cl, nil
}

// A target name is useful only with the same logical owner and a current
// verified observation on the selected physical DNS and entrance instances.
func (c *Engine) evidence(r plan.Report, ref plan.Reference, id string) (string, bool) {
	target, ok := c.direct(ref.EntranceID, ref.CNAME)
	if !ok || id == "" || c.state.Scopes[id] == "" {
		return "", false
	}
	digest := ""
	for _, s := range r.Steps {
		if s.Target != id || s.Host != ref.CNAME || s.Alternative {
			continue
		}
		if s.Want == nil || s.Action != "none" || !dependencies(s, r) {
			return "", false
		}
		if slices.ContainsFunc(s.Refs, func(v plan.Reference) bool {
			return v.Source == target.Source && v.EntranceID == ref.EntranceID && v.CNAME == "" && v.Backend == target.Backend
		}) {
			digest += memberConfirmation(s)
		}
	}
	return digest, digest != ""
}

func (c *Engine) aliasChecks(ref plan.Reference, id string) []string {
	var ids []string
	if c.platform.Targets[id].Type == "caddy" {
		ids = append(ids, id)
		for dns, o := range c.platform.Policies[ref.Policy].Targets {
			if o.DependsOn == id {
				ids = append(ids, c.platform.DirectDNS(dns, ref.CNAME))
			}
		}
	} else {
		ids = append(ids, c.platform.DirectDNS(id, ref.CNAME))
		if ref.InheritRoute {
			ids = append(ids, c.platform.Policies[ref.Policy].Targets[id].DependsOn)
		}
	}
	slices.Sort(ids)
	return ids
}

func (c *Engine) protectDependencies(r *plan.Report) {
	for n := range r.Steps {
		s := &r.Steps[n]
		if s.Want == nil || s.Action == "conflict" || s.Action == "confirm-delete" {
			continue
		}
		for _, ref := range s.Refs {
			if !ref.RequireBackend {
				continue
			}
			for _, id := range c.aliasChecks(ref, s.Target) {
				digest, ok := c.evidence(*r, ref, id)
				if !ok {
					s.Action, s.Reason = "wait", fmt.Sprintf("waiting for direct service %s on %s (%s)", ref.CNAME, id, c.platform.Targets[s.Target].DNSView())
				}
				s.PolicyDigest += digest
			}
		}
	}
	// Never release an old SNI between an exclusive DNS deletion and its
	// replacement. References survive the switch and a controller restart.
	for n := range r.Steps {
		s := &r.Steps[n]
		if s.Type != "SNI" || s.Want != nil || s.Action != "delete" {
			continue
		}
		for _, ref := range s.Replacements {
			required := map[string]bool{}
			pol := c.platform.Policies[ref.Policy]
			if pol.Mode == "manual" {
				s.Mode = "manual"
			}
			for id := range pol.Targets {
				if c.platform.Targets[id].Type != "caddy" {
					required[id] = true
				}
			}
			for _, d := range r.Steps {
				if d.Host != s.Host || d.Type == "SNI" || d.Alternative {
					continue
				}
				if !slices.ContainsFunc(d.Refs, func(v plan.Reference) bool { return v.EntranceID == ref.EntranceID && v.Source == ref.Source }) {
					continue
				}
				if d.Want != nil {
					delete(required, d.Target)
				}
				if d.Action != "none" && d.Action != "forget" || d.Want != nil && !dependencies(d, *r) {
					s.Action, s.Reason = "wait", "retain entrance until DNS replacement verified on "+d.Target
				}
				s.PolicyDigest += memberConfirmation(d)
			}
			if len(required) > 0 || len(pol.Targets) == 0 {
				s.Action, s.Reason = "wait", "retain entrance until replacement DNS is available"
			}
		}
	}
}

// Limit cross-target reads to the direct service and the DNS names needed
// to retire a route. Worker wakeups remain one-way (entrance to DNS).
func (c *Engine) extraReads(only string, in plan.Input) map[string]bool {
	extra := map[string]bool{}
	if only == "" {
		return extra
	}
	// Verifying a shared SNI requires every view attached to that route,
	// even when this worker is publishing only one of those views.
	routes := map[string]bool{}
	for _, cl := range in.Claims {
		if !cl.InheritRoute {
			continue
		}
		name, err := c.platform.Select(cl)
		if err != nil {
			continue
		}
		if dep := c.platform.Policies[name].Targets[only].DependsOn; dep != "" {
			routes[plan.Group(dep, cl.Host)] = true
		}
	}
	for _, cl := range in.Claims {
		name, err := c.platform.Select(cl)
		if err != nil {
			continue
		}
		pol := c.platform.Policies[name]
		_, stillUsed := pol.Targets[only]
		if !stillUsed && c.platform.Targets[only].Type == "caddy" {
			for _, i := range in.Inventory {
				if i.Host == cl.Host && i.Target == only && len(i.Replacements) > 0 {
					for id := range pol.Targets {
						extra[plan.Group(id, cl.Host)] = true
						if cl.RequireBackend {
							c.addDirectReads(extra, cl, name, id)
						}
					}
					for _, old := range in.Inventory {
						if old.Host == cl.Host {
							extra[plan.Group(old.Target, cl.Host)] = true
						}
					}
				}
			}
		}
		if cl.InheritRoute {
			for id := range pol.Targets {
				if routes[plan.Group(id, cl.Host)] {
					c.addDirectReads(extra, cl, name, id)
				}
			}
		}
		if stillUsed && cl.RequireBackend {
			c.addDirectReads(extra, cl, name, only)
		}
	}
	return extra
}

func (c *Engine) addDirectReads(extra map[string]bool, cl plan.Claim, name, only string) {
	for _, id := range c.aliasChecks(cl.Reference(name), only) {
		extra[plan.Group(id, cl.CNAME)] = true
		if target, ok := c.direct(cl.EntranceID, cl.CNAME); ok {
			for _, member := range target.members {
				policy, _ := c.platform.Select(member)
				dep := plan.Merge(c.platform.Targets[id].Defaults, c.platform.Policies[policy].Targets[id]).DependsOn
				if dep != "" {
					extra[plan.Group(dep, cl.CNAME)] = true
				}
			}
		}
	}
}
