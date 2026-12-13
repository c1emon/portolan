package docker

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	p "github.com/c1emon/portolan/internal/publication"
)

type Service struct {
	Claim
	Reason  string
	Elapsed time.Duration
}
type State struct {
	Source, Engine string
	Services       map[string]Service
	History        map[string]bool
}
type replicas struct {
	group   string
	service Service
	labeled bool
}

func (r *Reader) observe(list []Container) (map[string]replicas, error) {
	groups := map[string]replicas{}
	for _, c := range list {
		id, group, e := identity(c)
		if e != nil {
			return nil, e
		}
		claim, reason := declaration(c.Labels, r.Settings.Traefik)
		_, labeled := c.Labels["portolan.enable"]
		s := Service{Claim: claim, Reason: reason}
		if prev, ok := groups[id]; ok {
			labeled = labeled || prev.labeled
			if group == "" || prev.group != group || prev.service.Reason == "identity conflict" {
				s = Service{Reason: "identity conflict"}
			} else if !reflect.DeepEqual(s, prev.service) {
				s = Service{Reason: "replicas disagree"}
			}
		}
		groups[id] = replicas{group, s, labeled}
	}
	return groups, nil
}

// Advance never mutates the committed baseline. A failed or superseded scan
// cannot consume grace time or change contributions.
func (r *Reader) Advance(old State, o Observation, elapsed time.Duration) (State, []string, error) {
	if o.Err != nil {
		return State{}, nil, o.Err
	}
	if o.Engine == "" || old.Engine != "" && o.Engine != old.Engine {
		return State{}, nil, ErrEngine
	}
	groups, e := r.observe(o.Containers)
	if e != nil {
		return State{}, nil, e
	}
	next := State{Source: old.Source, Engine: o.Engine, Services: map[string]Service{}, History: maps.Clone(old.History)}
	if next.History == nil {
		next.History = map[string]bool{}
	}
	var issues []string
	for id, g := range groups {
		s := g.service
		switch s.Reason {
		case "disabled":
			continue
		case "":
			next.Services[id] = s
		default:
			prev, ok := old.Services[id]
			if ok {
				next.Services[id] = Service{Claim: prev.Claim, Reason: s.Reason}
			}
			if ok || g.labeled || s.Reason == "identity conflict" {
				issues = append(issues, id+" "+s.Reason)
			}
		}
	}
	for id, s := range old.Services {
		if _, ok := groups[id]; ok {
			continue
		}
		mode := r.Settings.Removal.Mode
		if mode != "grace" || s.Reason != "grace" {
			s.Elapsed = 0
		} else {
			delta := min(max(elapsed, 0), r.Interval)
			if delta >= r.Grace-s.Elapsed {
				continue
			}
			s.Elapsed += delta
		}
		s.Reason = mode
		next.Services[id] = s
		issues = append(issues, fmt.Sprintf("%s %s missing %s", id, mode, s.Elapsed))
	}
	return next, issues, nil
}

func (s State) Snapshot() (p.Snapshot, []string) {
	out := p.Snapshot{Source: s.Source, Format: p.IndependentFormat, Synced: true}
	out.Complete()
	byHost := map[string][]string{}
	for id, svc := range s.Services {
		for _, h := range svc.Hosts {
			byHost[h] = append(byHost[h], id)
		}
	}
	var issues []string
	for _, h := range slices.Sorted(maps.Keys(byHost)) {
		ids := byHost[h]
		slices.Sort(ids)
		first := s.Services[ids[0]]
		ready, conflict := false, false
		for _, id := range ids {
			svc := s.Services[id]
			ready = ready || svc.Reason == ""
			conflict = conflict || svc.Backend != first.Backend || svc.Policy != first.Policy
		}
		ref := p.Ref{Object: "docker/" + h, Host: h, Parent: "docker"}
		if conflict {
			issues = append(issues, h+" conflicting references: "+strings.Join(ids, ", "))
		}
		if ready && !conflict {
			out.Ready = append(out.Ready, p.Declaration{Ref: ref, Backend: first.Backend, Policy: first.Policy})
		} else if s.History[h] {
			out.Waiting = append(out.Waiting, p.Pending{Ref: ref, Reason: "docker_unconfirmed"})
		}
	}
	return out, issues
}
