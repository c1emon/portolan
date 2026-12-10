package controller

import (
	"context"
	"crypto/rand"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
	"github.com/c1emon/portolan/internal/store"
)

type Source struct {
	Snapshot p.Snapshot
	Active   []p.Declaration
}
type State struct {
	Sources        map[string]Source
	Inventory      map[string]plan.Item
	Owners, Scopes map[string]string
	PreviousOwners map[string]string
	Bindings       map[string]string
	Migrations     map[string][]plan.Item
}
type Engine struct {
	mu         sync.Mutex
	db         store.DB
	state      State
	platform   plan.Platform
	adapters   map[string]pub.Adapter
	storageErr error
}

func Open(db store.DB) (*Engine, error) {
	c := &Engine{db: db, state: State{PreviousOwners: map[string]string{}, Sources: map[string]Source{}, Inventory: map[string]plan.Item{}, Owners: map[string]string{}, Scopes: map[string]string{}, Bindings: map[string]string{}, Migrations: map[string][]plan.Item{}}}
	return c, db.Load("controller", &c.state)
}
func (c *Engine) save() error {
	if c.storageErr == nil {
		c.storageErr = c.db.Save("controller", c.state)
	}
	return c.storageErr
}
func (c *Engine) Configure(ctx context.Context, f plan.Platform, ad map[string]pub.Adapter) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	caps := map[string][]string{}
	scopes := map[string]string{}
	bindings := map[string]string{}
	used := map[string]string{}
	for id, a := range ad {
		caps[id] = a.Types()
		v, e := a.Scope(ctx)
		if e != nil || v == "" {
			return fmt.Errorf("unverified target identity %s", id)
		}
		if physical, ok := a.(interface {
			PhysicalKeys(context.Context) ([]string, error)
		}); ok {
			keys, e := physical.PhysicalKeys(ctx)
			if e != nil {
				return fmt.Errorf("cannot confirm physical scope for %s", id)
			}
			for _, key := range keys {
				if prior := used[key]; prior != "" && prior != id {
					return fmt.Errorf("physical target overlap between %s and %s", id, prior)
				}
				used[key] = id
			}
		}
		scopes[id] = v
		t := f.Targets[id]
		parts := []string{t.Type, v, t.Zone, t.View}
		if a, ok := a.(interface{ Binding() string }); ok {
			parts = append(parts, a.Binding())
		}
		bindings[id] = strings.Join(parts, "|")
		if prior := c.state.Bindings[id]; prior != "" && prior != bindings[id] {
			return fmt.Errorf("target %s changed management binding", id)
		}
	}
	if e := f.Validate(caps); e != nil {
		return e
	}
	for id, v := range c.state.Scopes {
		if w, ok := scopes[id]; ok && w != v {
			return fmt.Errorf("target %s changed scope", id)
		}
		for _, i := range c.state.Inventory {
			if i.Target == id {
				if _, ok := scopes[id]; !ok {
					return fmt.Errorf("retain target %s until cleanup", id)
				}
				used[v] = id
			}
		}
	}
	for id, v := range scopes {
		if old := used[v]; old != "" && old != id {
			return fmt.Errorf("overlapping target scopes %s and %s", old, id)
		}
		used[v] = id
	}
	for id, v := range scopes {
		c.state.Scopes[id] = v
		c.state.Bindings[id] = bindings[id]
	}
	if e := c.save(); e != nil {
		return e
	}
	c.platform, c.adapters = f, ad
	return nil
}
func (c *Engine) Accept(identity string, s p.Snapshot) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storageErr != nil {
		return c.storageErr
	}
	if identity != s.Source {
		return fmt.Errorf("source binding mismatch")
	}
	if e := s.Validate(); e != nil {
		return e
	}
	old := c.state.Sources[identity]
	if s.Version <= old.Snapshot.Version {
		if reflect.DeepEqual(s, old.Snapshot) {
			return nil
		}
		return fmt.Errorf("stale or conflicting snapshot")
	}
	active := slices.Clone(s.Ready)
	for _, d := range old.Active {
		if waiting(s, d) && !slices.ContainsFunc(active, func(v p.Declaration) bool { return v.Ref == d.Ref }) {
			active = append(active, d)
		}
	}
	c.state.Sources[identity] = Source{s, active}
	if e := c.save(); e != nil {
		c.state.Sources[identity] = old
		return e
	}
	return nil
}
func waiting(s p.Snapshot, d p.Declaration) bool {
	return slices.ContainsFunc(s.Waiting, func(w p.Pending) bool {
		return w.Parent == d.Parent && w.Object == d.Object && (w.Host == "" || w.Host == d.Host)
	})
}
func (c *Engine) calculate(ctx context.Context) plan.Report {
	if c.storageErr != nil {
		return plan.Report{Issues: []string{"persistent state unavailable"}}
	}
	in := plan.Input{Platform: c.platform, Inventory: c.state.Inventory, Owners: c.state.Owners, Views: map[string]pub.View{}, Errors: map[string]string{}, Waiting: map[plan.Association]bool{}}
	names := map[string][2]string{}
	add := func(t, h string) { names[plan.Group(t, h)] = [2]string{t, h} }
	for src, v := range c.state.Sources {
		for _, d := range v.Active {
			cl := plan.Claim{Source: src, Declaration: d}
			in.Claims = append(in.Claims, cl)
			if waiting(v.Snapshot, d) {
				in.Waiting[plan.Association{Source: src, Ref: d.Ref}] = true
			}
			n, e := c.platform.Select(cl)
			if e == nil {
				for t := range c.platform.Policies[n].Targets {
					add(t, d.Host)
				}
			}
		}
	}
	for _, i := range c.state.Inventory {
		add(i.Target, i.Host)
	}
	for g, n := range names {
		a := c.adapters[n[0]]
		if a == nil {
			in.Errors[g] = "target unavailable"
			continue
		}
		scope, e := a.Scope(ctx)
		if e != nil || scope != c.state.Scopes[n[0]] {
			in.Errors[g] = "target identity unconfirmed"
			continue
		}
		v, e := a.Read(ctx, n[1])
		if e != nil {
			in.Errors[g] = e.Error()
			continue
		}
		in.Views[g] = v
	}
	report := plan.Build(in)
	for source, state := range c.state.Sources {
		for _, w := range state.Snapshot.Waiting {
			report.Issues = append(report.Issues, fmt.Sprintf("%s %s %s %s: %s", source, w.Object, w.Parent, w.Host, w.Reason))
		}
	}
	slices.Sort(report.Issues)
	for n, step := range report.Steps {
		if !dependencies(step, report) && step.Reason == "" {
			report.Steps[n].Reason = "waiting for verified entrance " + step.DependsOn
		}
	}
	return report
}
func (c *Engine) Plan(ctx context.Context) plan.Report {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calculate(ctx)
}
func Confirmation(s plan.Step) string {
	i := s.Item
	i.Action = s.Action
	if s.Action == "adopt" {
		i.RemoteID = s.MemberID
	}
	i.Observed = s.Seen
	i.ObservedAt = time.Time{}
	i.Last = pub.Result{}
	return i.Confirmation()
}
func (c *Engine) Transfer(ctx context.Context, entry, from, to string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := map[string]bool{}
	for src, v := range c.state.Sources {
		for _, d := range v.Active {
			if plan.Logical(plan.Claim{Source: src, Declaration: d}) == entry {
				seen[src] = true
			}
		}
	}
	if from == to || !seen[to] || !seen[from] || c.state.Owners[entry] != "" && c.state.Owners[entry] != from {
		return fmt.Errorf("source ownership changed")
	}
	c.state.PreviousOwners[entry] = from
	c.state.Owners[entry] = to
	return c.save()
}
func (c *Engine) Adopt(ctx context.Context, token string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.calculate(ctx).Steps {
		if s.Action != "adopt" || s.MemberID == "" || s.Want == nil || Confirmation(s) != token {
			continue
		}
		for _, m := range s.Seen.Members {
			if m.ID == s.MemberID && (m.ManualOnly || c.platform.Targets[s.Target].Type == "oxidns" && (s.Seen.Pending || m.Value != *s.Want)) {
				return fmt.Errorf("manual rule migration pending")
			}
		}
		i := s.Item
		i.RemoteID = s.MemberID
		i.Proof = ""
		for _, m := range s.Seen.Members {
			if m.ID == s.MemberID {
				i.Proof = m.Proof
				break
			}
		}
		c.state.Inventory[i.Key()] = i
		return c.save()
	}
	return fmt.Errorf("confirmation expired or ambiguous")
}
func dependencies(s plan.Step, r plan.Report) bool {
	if s.DependsOn == "" || s.Want == nil {
		return true
	}
	for _, d := range r.Steps {
		if d.Host == s.Host && d.Target == s.DependsOn && d.Want != nil && d.Action == "none" {
			return true
		}
	}
	return false
}

func approvedMembers(selected plan.Step, r plan.Report) map[string]*pub.Value {
	allowed := map[string]*pub.Value{}
	for _, s := range r.Steps {
		if s.Target != selected.Target || s.Key() != selected.Key() && (s.Mode != "auto" || !dependencies(s, r)) {
			continue
		}
		switch s.Action {
		case "create", "update", "delete", "verify", "forget", "none":
		default:
			continue
		}
		for _, id := range []string{s.MemberID, s.RemoteID, s.Proof} {
			if id != "" {
				allowed[id] = s.Want
			}
		}
	}
	return allowed
}

// Recalculate before each mutation. Releasing the lock between steps lets new
// policy and snapshot decisions invalidate queued work.
func (c *Engine) Run(ctx context.Context, confirmation string) (plan.Report, error) {
	return c.run(ctx, confirmation, nil)
}
func (c *Engine) run(ctx context.Context, confirmation string, refresh func()) (plan.Report, error) {
	attempted := map[string]bool{}
	authorized := confirmation == ""
	for {
		if e := ctx.Err(); e != nil {
			return plan.Report{}, e
		}
		if refresh != nil {
			refresh()
		}
		c.mu.Lock()
		if c.storageErr != nil {
			e := c.storageErr
			c.mu.Unlock()
			return plan.Report{}, e
		}
		r := c.calculate(ctx)
		progress := false
		for _, s := range r.Steps {
			k := s.Key()
			if !dependencies(s, r) {
				continue
			}
			if s.Action == "none" {
				i := s.Item
				i.RemoteID = s.MemberID
				i.Last = pub.Result{Status: pub.Verified, ID: s.MemberID}
				i.Action = ""
				i.Observed = s.Seen
				if !reflect.DeepEqual(c.state.Inventory[k], i) {
					i.ObservedAt = time.Now().UTC()
					c.state.Inventory[k] = i
					if e := c.save(); e != nil {
						c.mu.Unlock()
						return r, e
					}
				}
				continue
			}
			if attempted[k] && s.Action != "forget" {
				continue
			}
			if confirmation != "" {
				if Confirmation(s) != confirmation {
					continue
				}
				authorized = true
			} else if s.Mode != "auto" {
				continue
			}
			switch s.Action {
			case "create", "update", "delete", "forget", "verify":
			default:
				continue
			}
			attempted[k] = true
			progress = true
			i := s.Item
			if s.Action == "forget" {
				delete(c.state.Inventory, k)
			} else {
				if s.Action == "create" && (i.Proof == "" || i.RemoteID != "") {
					i.Proof = rand.Text()
					i.RemoteID = ""
				}
				if s.Action == "delete" {
					var next []plan.Item
					for _, candidate := range r.Steps {
						if candidate.Host == i.Host && candidate.Target == i.Target && candidate.Want != nil && candidate.Type != i.Type {
							next = append(next, candidate.Item)
						}
					}
					if len(next) > 0 {
						c.state.Migrations[plan.Group(i.Target, i.Host)] = next
					}
				}
				i.Action = s.Action
				i.Observed = s.Seen
				i.ObservedAt = time.Now().UTC()
				i.Last = pub.Result{Status: pub.Unknown}
				c.state.Inventory[k] = i
				if e := c.save(); e != nil {
					c.mu.Unlock()
					return r, e
				}
				result := c.adapters[i.Target].Write(ctx, pub.Change{Host: i.Host, ID: s.MemberID, Proof: i.Proof, Before: s.Seen, Want: i.Want, Approved: approvedMembers(s, r)})
				i.Last = result
				if result.ID != "" {
					i.RemoteID = result.ID
				}
				c.state.Inventory[k] = i
			}
			if e := c.save(); e != nil {
				c.mu.Unlock()
				return r, e
			}
			break
		}
		if !progress {
			for name := range c.state.Migrations {
				complete := true
				for _, s := range r.Steps {
					if plan.Group(s.Target, s.Host) == name && s.Action != "none" {
						complete = false
						break
					}
				}
				if complete {
					delete(c.state.Migrations, name)
					if e := c.save(); e != nil {
						c.mu.Unlock()
						return r, e
					}
				}
			}
		}
		c.mu.Unlock()
		if !progress {
			if !authorized {
				return r, fmt.Errorf("confirmation expired or blocked")
			}
			return r, nil
		}
	}
}
