package controller

import (
	"fmt"
	"reflect"
	"slices"

	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
)

// A snapshot is the exact envelope used for detecting replay. Active and
// Backends contain only accepted records, including the previous record for
// an entry whose replacement was rejected.
func accepted(f plan.Platform, old Source, s p.Snapshot) Source {
	next := Source{Snapshot: s}
	rejected := map[p.Ref]bool{}
	for _, d := range s.Ready {
		cl := plan.Claim{Source: s.Source, Declaration: d}
		if _, err := f.Select(cl); err != nil {
			next.Issues = append(next.Issues, fmt.Sprintf("%s %s %s: %v", s.Source, d.Object, d.Host, err))
			rejected[d.Ref] = true
			continue
		}
		if d.InheritRoute && !slices.ContainsFunc(old.Active, func(v p.Declaration) bool { return reflect.DeepEqual(d, v) }) {
			next.Candidates = append(next.Candidates, d)
			rejected[d.Ref] = true
			continue
		}
		next.Active = append(next.Active, d)
	}
	for _, d := range old.Active {
		if rejected[d.Ref] || waiting(s, d) && !slices.ContainsFunc(next.Active, func(v p.Declaration) bool { return v.Ref == d.Ref }) {
			next.Active = append(next.Active, d)
		}
	}
	next.Backends = make(map[string]p.Backend, len(s.Backends))
	for _, b := range s.Backends {
		err := b.Validate()
		if err == nil && !backendAuthorized(f, s.Source, b) {
			err = fmt.Errorf("backend definition not authorized")
		}
		if err != nil {
			next.Issues = append(next.Issues, fmt.Sprintf("%s backend %s: %v", s.Source, b.Name, err))
			if previous, ok := old.Backends[b.Name]; ok {
				next.Backends[b.Name] = previous
			}
			continue
		}
		next.Backends[b.Name] = b
	}
	return next
}

func backendAuthorized(f plan.Platform, source string, b p.Backend) bool {
	owner, ok := f.BackendSources[b.Name]
	return ok && owner.Source == source && owner.Gateway == b.Gateway && (owner.Gateway == "" || owner.Gateway == b.Object)
}

// resolvedClaim uses the latest observations at plan time. An explicit grant
// change or an observation from another source therefore takes effect without
// requiring the declaring agent to send another snapshot.
func (c *Engine) resolvedClaim(source string, d p.Declaration) (plan.Claim, error) {
	cl := plan.Claim{Source: source, Declaration: d}
	b, err := c.platform.BindingFor(cl)
	if err != nil {
		return cl, err
	}
	cl.Path = c.state.Sources[source].Snapshot.Path
	cl.EntranceID = b.Entrance
	if !b.AllowsDomain(d.Host) {
		return cl, plan.ErrDomainDenied
	}

	if d.InheritRoute {
		return c.inherited(cl, b)
	}
	if d.CNAME != "" {
		return cl, nil
	}
	name, err := b.SelectBackend(d.Backend)
	if err != nil {
		return cl, err
	}
	sourceID := c.platform.BackendSources[name].Source
	backend, ok := c.state.Sources[sourceID].Backends[name]
	if !ok || !backendAuthorized(c.platform, sourceID, backend) {
		return cl, fmt.Errorf("backend %s awaiting observation", name)
	}
	if backend.Reason != "" {
		return cl, fmt.Errorf("backend %s awaiting confirmation: %s", name, backend.Reason)
	}
	// Preserve the selected name even when the declaration used the binding's
	// default. Equal addresses alone do not identify the authorized backend.
	cl.Backend, cl.BackendObject = name, backend.Object
	cl.Addresses, cl.Port = backend.Addresses, backend.Port
	return cl, nil
}
