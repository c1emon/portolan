package controller

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"maps"
	"time"

	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
)

func (c *Engine) settle(r plan.Report) error {
	if len(r.Recovered) == 0 {
		return nil
	}
	maps.Copy(c.state.Inventory, r.Recovered)
	return c.save()
}

// Retiring slots carry historical references. Bind removals to the current
// desired members and their grants as well, including during a backend
// switch that leaves the surviving addresses unchanged.
func bindDNSRemovals(r *plan.Report) {
	unsafe := map[string]bool{}
	for _, s := range r.Steps {
		if s.Want == nil && s.Action != "delete" && s.Action != "forget" {
			unsafe[plan.Group(s.Target, s.Host)] = true
		}
	}
	for n, old := range r.Steps {
		if old.Type == "SNI" || old.Action != "delete" {
			continue
		}
		step := &r.Steps[n]
		h := sha256.New()
		h.Write([]byte(old.PolicyDigest))
		for _, next := range r.Steps {
			if next.Alternative || next.Target != old.Target || next.Host != old.Host || next.Want == nil {
				continue
			}
			// A replacement can span address families or shrink an RRset.
			// Only a standalone withdrawal has no replacement to check.
			if !dependencies(next, *r) {
				step.Action = "wait"
				step.Reason = "retain " + old.Type + " until replacement entrance is verified: " + next.DependsOn
				break
			}
			// Addresses can coexist. Wait for the replacement's observed
			// binding, but not its TTL: a shared TTL change may itself be
			// waiting for this removal. CNAMEs must be removed first.
			exclusive := (old.Type == "CNAME") != (next.Type == "CNAME")
			if exclusive && unsafe[plan.Group(old.Target, old.Host)] {
				step.Action, step.Reason = "wait", "verify all exiting members before exclusive migration"
				break
			}
			verified := next.Action == "none"
			if old.Scope != "" {
				verified = next.MemberID != "" && next.MemberID == next.Proof && next.Confirmed != nil && next.Confirmed.Data == next.Want.Data
			}
			if exclusive && (next.Action == "conflict" || next.Action == "adopt" || next.Action == "wait" && next.Reason != "awaiting removal of incompatible type") || !exclusive && !verified {
				step.Action = "wait"
				step.Reason = "retain " + old.Type + " until replacement address is verified: " + next.Want.Data
				break
			}
			if next.Mode == "manual" {
				step.Mode = "manual"
			}
			h.Write([]byte(memberConfirmation(next)))
			step.PolicyDigest = fmt.Sprintf("%x", h.Sum(nil))
		}
	}
}

// Steps are sorted by stable inventory key. Bind every member and the
// verified entrance observation to the same confirmation.
func groupConfirmations(r *plan.Report) {
	sets := map[string][]int{}
	for n, s := range r.Steps {
		if s.RRset != "" {
			sets[s.RRset] = append(sets[s.RRset], n)
		}
	}
	for _, indices := range sets {
		h := sha256.New()
		first := r.Steps[indices[0]]
		ready := true
		for _, n := range indices {
			s := r.Steps[n]
			if !dependencies(s, *r) || s.Mode != first.Mode || s.Want.TTL != first.Want.TTL || s.DependsOn != first.DependsOn {
				ready = false
			}
			h.Write([]byte(memberConfirmation(s)))
		}
		for _, d := range r.Steps {
			if d.Target == first.DependsOn && d.Host == first.Host {
				h.Write([]byte(memberConfirmation(d)))
			}
		}
		token := fmt.Sprintf("%x", h.Sum(nil))
		for _, n := range indices {
			if ready {
				r.Steps[n].GroupToken = token
			} else {
				r.Steps[n].Action = "wait"
				r.Steps[n].Reason = "RRset authorization or entrance dependency incomplete"
			}
		}
	}
}

func prepareDNS(s plan.Step, keys []string) (plan.Item, error) {
	i := s.Item
	var before *pub.Value
	after := i.Want
	selected := ""
	if s.Action == "create" || s.Action == "adopt" {
		i.Proof = rand.Text()
		i.RemoteID = ""
	}
	for _, m := range s.Seen.Members {
		if m.ID != s.MemberID {
			continue
		}
		if s.Action == "adopt" {
			selected = m.ID
			after = &m.Value
		} else {
			before = &m.Value
		}
	}
	if s.Action == "adopt" && selected == "" || (s.Action == "delete" || s.Action == "update") && before == nil {
		return i, fmt.Errorf("missing DNS selection for %s", s.Key())
	}
	i.PendingWrite = &plan.Mutation{Before: before, After: after, Selected: selected, Authorization: Confirmation(s), Keys: keys}
	i.Attempt = rand.Text()
	i.Action = s.Action
	i.Observed = s.Seen
	i.ObservedAt = time.Now().UTC()
	i.Last = pub.Result{Status: pub.Unknown}
	return i, nil
}

// Persist the precise authorization and both possible observations before
// dispatch. A receipt without verified readback leaves the images intact.
func (c *Engine) mutateDNS(ctx context.Context, s plan.Step, r plan.Report) (pub.Result, error) {
	_, ok := c.adapters[s.Target].(pub.MarkerAdapter)
	if !ok {
		return pub.Result{}, fmt.Errorf("target %s lacks DNS ownership support", s.Target)
	}
	steps := []plan.Step{s}
	keys := []string{s.Key()}
	approved := map[string]*pub.Value{}
	if s.RRset != "" {
		for _, other := range r.Steps {
			if other.RRset != s.RRset {
				continue
			}
			if s.GroupToken != "" && other.GroupToken == s.GroupToken && dependencies(other, r) {
				approved[other.Proof] = other.Want
			}
			if other.Key() != s.Key() {
				steps = append(steps, other)
				keys = append(keys, other.Key())
			}
		}
		if len(approved) != len(keys) {
			return pub.Result{}, fmt.Errorf("incomplete approval for %s", s.RRset)
		}
	}
	pending := map[string]plan.Item{}
	for _, step := range steps {
		item, err := prepareDNS(step, keys)
		if err != nil {
			return pub.Result{}, err
		}
		pending[item.Key()] = item
	}
	i := pending[s.Key()]
	approved[i.Proof] = i.PendingWrite.After
	change := pub.Change{Host: i.Host, ID: s.MemberID, Proof: i.Proof, Before: s.Seen, Want: i.PendingWrite.After, Approved: approved}
	send, result := c.prepare(ctx, s, change)
	if send == nil {
		return result, nil
	}
	release := c.reserve(ctx, s)
	if release == nil {
		return pub.Result{Status: pub.Rejected, Reason: "not dispatched"}, nil
	}
	defer release()
	maps.Copy(c.state.Inventory, pending)
	if err := c.save(); err != nil {
		return pub.Result{}, err
	}
	result = c.dispatch(ctx, s, send)
	for key, item := range pending {
		current := c.state.Inventory[key]
		if current.Attempt != item.Attempt {
			return result, fmt.Errorf("DNS operation evidence changed")
		}
		item.Refs = current.Refs
		item.Last = result
		switch result.Status {
		case pub.Verified:
			item.Confirmed = item.PendingWrite.After
			item.Last.ID = item.Proof
			item.RemoteID = item.Proof
			item.Absent = item.Confirmed == nil
			item.PendingWrite = nil
		case pub.Conflict, pub.Rejected:
			item.Confirmed = item.PendingWrite.Before
			item.Absent = item.Confirmed == nil
			item.PendingWrite = nil
		}
		if result.Status == pub.Verified && item.Absent {
			delete(c.state.Inventory, key)
		} else {
			c.state.Inventory[key] = item
		}
	}
	return result, c.save()
}
