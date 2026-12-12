package controller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"log"
	"reflect"
	"slices"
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
	Backends map[string]p.Backend
	Issues   []string
}
type State struct {
	Sources          map[string]Source
	Inventory        map[string]plan.Item
	Owners, Scopes   map[string]string
	PreviousOwners   map[string]string
	Bindings         map[string]string
	EntranceBindings map[string]string
	Migrations       map[string][]plan.Item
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
	// Backends is omitted in persisted JSON when empty. Give explicit empty
	// lists the same replay identity on both sides of a restart.
	if len(s.Backends) == 0 {
		s.Backends = nil
	}
	old := c.state.Sources[identity]
	if s.Version <= old.Snapshot.Version {
		if reflect.DeepEqual(s, old.Snapshot) {
			return nil
		}
		return fmt.Errorf("stale or conflicting snapshot")
	}
	if old.Snapshot.Format == p.IndependentFormat && s.Format != p.IndependentFormat {
		return fmt.Errorf("snapshot format downgrade")
	}
	c.state.Sources[identity] = accepted(c.platform, old, s)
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
	in := plan.Input{Platform: c.platform, Scopes: c.state.Scopes, Inventory: c.state.Inventory, Owners: c.state.Owners, Views: map[string]pub.View{}, Errors: map[string]string{}, Waiting: map[plan.Association]bool{}, PendingBackends: map[plan.Association]string{}}
	names := map[string][2]string{}
	add := func(t, h string) { names[plan.Group(t, h)] = [2]string{t, h} }
	for src, v := range c.state.Sources {
		for _, d := range v.Active {
			cl, err := c.resolvedClaim(src, d)
			if err != nil {
				in.PendingBackends[plan.Association{Source: src, Ref: d.Ref}] = err.Error()
			}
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
			if e != nil && c.platform.Targets[n[0]].Type == "rfc2136" {
				in.Errors[g] += ": " + e.Error()
			}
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
		report.Issues = append(report.Issues, state.Issues...)
		for _, backend := range state.Backends {
			if backend.Reason != "" && backendAuthorized(c.platform, source, backend) {
				report.Issues = append(report.Issues, fmt.Sprintf("%s backend %s: %s", source, backend.Name, backend.Reason))
			}
		}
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
	guardAliasReplacements(&report)
	groupConfirmations(&report)
	return report
}
func (c *Engine) Plan(ctx context.Context) plan.Report {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calculate(ctx)
}
func Confirmation(s plan.Step) string {
	if s.RRset != "" {
		return s.GroupToken
	}
	return memberConfirmation(s)
}
func memberConfirmation(s plan.Step) string {
	i := s.Item
	i.Action = s.Action
	if s.Action == "adopt" {
		i.RemoteID = s.MemberID
	}
	i.Observed = s.Seen
	i.ObservedAt = time.Time{}
	i.Last = pub.Result{}
	if s.Scope != "" {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(s.Scope+"\x00"+s.PolicyDigest+i.Confirmation())))
	}
	return i.Confirmation()
}
func (c *Engine) Transfer(ctx context.Context, entry, from, to string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	owner := c.state.Owners[entry]
	if from == to || from == "" || to == "" || owner != "" && owner != from {
		return fmt.Errorf("source ownership changed")
	}
	if owner == "" {
		hasInventory, fromTracked := false, false
		for _, item := range c.state.Inventory {
			for _, ref := range item.Refs {
				if ref.Entrance(item.Host) == entry {
					hasInventory = true
					fromTracked = fromTracked || ref.Source == from
				}
			}
		}
		if hasInventory && !fromTracked {
			return fmt.Errorf("old source does not own the tracked publication")
		}
		if !hasInventory {
			if _, err := c.transferReferences(entry, from, false); err != nil {
				return err
			}
		}
	}
	replacement, err := c.transferReferences(entry, to, true)
	if err != nil {
		return err
	}
	// Transfer cleanup authority for previously selected targets too. The
	// destination can withdraw before its first reconcile or after restart.
	replaceRefs := func(item plan.Item) plan.Item {
		var keep []plan.Reference
		for _, ref := range item.Refs {
			if ref.Entrance(item.Host) != entry {
				keep = append(keep, ref)
			}
		}
		if len(keep) != len(item.Refs) {
			item.Refs = append(keep, replacement...)
		}
		return item
	}
	for key, item := range c.state.Inventory {
		c.state.Inventory[key] = replaceRefs(item)
	}
	for _, items := range c.state.Migrations {
		for i, item := range items {
			items[i] = replaceRefs(item)
		}
	}
	c.state.PreviousOwners[entry] = from
	c.state.Owners[entry] = to
	return c.save()
}

func (c *Engine) transferReferences(entry, source string, requireReady bool) ([]plan.Reference, error) {
	state := c.state.Sources[source]
	var refs []plan.Reference
	for _, d := range state.Active {
		claim, resolveErr := c.resolvedClaim(source, d)
		if plan.Logical(claim) != entry {
			continue
		}
		if resolveErr != nil {
			return nil, resolveErr
		}
		if requireReady {
			if waiting(state.Snapshot, d) {
				return nil, fmt.Errorf("destination source association awaiting confirmation")
			}
			if !slices.ContainsFunc(state.Snapshot.Ready, func(v p.Declaration) bool { return reflect.DeepEqual(v, d) }) {
				return nil, fmt.Errorf("destination declaration rejected in latest snapshot")
			}
		}
		policy, err := c.platform.Select(claim)
		if err != nil {
			return nil, err
		}
		intents, err := c.platform.Resolve(claim, policy)
		if err != nil {
			return nil, err
		}
		if len(intents) == 0 {
			return nil, fmt.Errorf("transfer policy has no active targets")
		}
		refs = append(refs, claim.Reference(policy))
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("no authorized declaration for source %s", source)
	}
	return refs, nil
}
func (c *Engine) Adopt(ctx context.Context, token string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.calculate(ctx)
	for _, s := range r.Steps {
		if s.Action != "adopt" || s.MemberID == "" || s.Want == nil || Confirmation(s) != token {
			continue
		}
		if c.platform.Targets[s.Target].Type == "rfc2136" {
			if !dependencies(s, r) {
				return fmt.Errorf("adoption dependency unverified")
			}
			if err := c.settle(r); err != nil {
				return err
			}
			result, err := c.mutateDNS(ctx, s, r)
			if err != nil {
				return err
			}
			if result.Status != pub.Verified {
				return fmt.Errorf("DNS adoption %s: %s", result.Status, result.Reason)
			}
			return nil
		}
		verifier, verifiesReload := c.adapters[s.Target].(pub.AdoptionVerifier)
		for _, m := range s.Seen.Members {
			if m.ID == s.MemberID && (m.ManualOnly || c.platform.Targets[s.Target].Type == "oxidns" && (s.Seen.Pending && !verifiesReload || m.Value != *s.Want)) {
				return fmt.Errorf("manual rule migration pending")
			}
		}
		if verifiesReload {
			change := pub.Change{Host: s.Host, ID: s.MemberID, Before: s.Seen, Want: s.Want}
			if err := verifier.ConfirmAdoption(ctx, change); err != nil {
				return err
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

func executable(action string) bool {
	switch action {
	case "create", "update", "delete", "forget", "verify":
		return true
	default:
		return false
	}
}

func approvedMembers(selected plan.Step, r plan.Report) map[string]*pub.Value {
	allowed := map[string]*pub.Value{}
	for _, s := range r.Steps {
		if selected.Scope != "" {
			if selected.RRset != "" && s.RRset == selected.RRset && s.GroupToken != "" && s.GroupToken == selected.GroupToken && dependencies(s, r) {
				allowed[s.Proof] = s.Want
			}
			continue
		}
		if s.Target != selected.Target || s.Key() != selected.Key() && (s.Mode != "auto" || !dependencies(s, r)) {
			continue
		}
		if s.Action != "none" && !executable(s.Action) {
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
		if err := c.settle(r); err != nil {
			c.mu.Unlock()
			return r, err
		}
		progress := false
		for _, s := range r.Steps {
			k := s.Key()
			// A previously persisted transfer can predate atomic reference
			// replacement. Keep recovered cleanup authority even in manual mode.
			if previous := c.state.Inventory[k]; s.Want == nil && !slices.Equal(previous.Refs, s.Refs) {
				previous.Refs = s.Refs
				c.state.Inventory[k] = previous
				if e := c.save(); e != nil {
					c.mu.Unlock()
					return r, e
				}
			}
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
			attemptKey := k
			if s.RRset != "" {
				attemptKey = s.RRset
			} else if s.Scope != "" && s.Action == "update" && s.Confirmed != nil && s.Confirmed.Data == s.Want.Data {
				attemptKey += "/ttl"
			}
			if attempted[attemptKey] && s.Action != "forget" {
				continue
			}
			if !executable(s.Action) {
				continue
			}
			// Retire verified inventory as part of the previously authorized
			// deletion, including after restart. This makes no target write.
			prior := c.state.Inventory[k]
			finishDelete := s.Action == "forget" && prior.Want == nil && (prior.Action == "delete" || prior.Action == "verify")
			if confirmation != "" {
				if Confirmation(s) == confirmation {
					authorized = true
				} else if !finishDelete {
					continue
				}
			} else if s.Mode != "auto" && !finishDelete {
				continue
			}
			attempted[attemptKey] = true
			progress = true
			i := s.Item
			if s.Action == "forget" {
				delete(c.state.Inventory, k)
			} else {
				if s.Action == "create" && (i.Proof == "" || i.RemoteID != "") && c.platform.Targets[s.Target].Type != "rfc2136" {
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
				if c.platform.Targets[s.Target].Type == "rfc2136" {
					result, err := c.mutateDNS(ctx, s, r)
					if err != nil {
						c.mu.Unlock()
						return r, err
					}
					if confirmation != "" && result.Status != pub.Verified {
						updated := c.calculate(ctx)
						c.mu.Unlock()
						return updated, fmt.Errorf("%s DNS %s: %s", k, result.Status, result.Reason)
					}
					if result.Status != pub.Verified {
						// Background reconciliation has no caller to inspect this
						// receipt, and a later successful read can replace Last.
						log.Printf("RFC 2136 %s %s: %s: %s", k, s.Action, result.Status, result.Reason)
					}
					break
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
