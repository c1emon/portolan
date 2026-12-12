package controller

import (
	"context"
	"crypto/rand"
	"fmt"
	"log"
	"time"

	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
)

// Called with mu held. No reservation exists while preparing a write.
// Re-plan after blocking preflight so both dependencies and the selected
// target must still match the original approval.
func (c *Engine) prepare(ctx context.Context, s plan.Step, change pub.Change) (func() pub.Result, pub.Result) {
retry:
	generation := c.configRevision
	a := c.adapters[s.Target]
	preflight, ok := a.(pub.Preparer)
	if !ok {
		if s.Action == "adopt" {
			return func() pub.Result { return a.(pub.MarkerAdapter).Adopt(ctx, change) }, pub.Result{}
		}
		return func() pub.Result { return a.Write(ctx, change) }, pub.Result{}
	}
	c.mu.Unlock()
	send, result := preflight.Prepare(ctx, change, s.Action == "adopt")
	c.mu.Lock()
	if send == nil && generation == c.configRevision {
		return nil, result
	}
	r := c.calculate(ctx)
	if !c.allowed(ctx) {
		return nil, pub.Result{Status: pub.Conflict, Reason: "authorization revoked"}
	}
	for _, now := range r.Steps {
		if now.Key() == s.Key() && now.Action == s.Action && dependencies(now, r) && Confirmation(now) == Confirmation(s) {
			// A stable scope does not imply the same endpoint or credentials.
			if generation != c.configRevision {
				goto retry
			}
			return send, pub.Result{}
		}
	}
	return nil, pub.Result{Status: pub.Conflict, Reason: "confirmation expired during preflight"}
}

func (c *Engine) execute(ctx context.Context, s plan.Step, r plan.Report) (pub.Result, error) {
	k := s.Key()
	if s.Action == "forget" {
		delete(c.state.Inventory, k)
		return pub.Result{Status: pub.Verified}, c.save()
	}
	if c.platform.Targets[s.Target].Type == "rfc2136" {
		return c.mutateDNS(ctx, s, r)
	}
	i := s.Item
	if s.Action == "create" {
		i.Proof = rand.Text()
		i.RemoteID = ""
	}
	send, result := c.prepare(ctx, s, pub.Change{Host: i.Host, ID: s.MemberID, Proof: i.Proof, Before: s.Seen, Want: i.Want})
	if send == nil {
		return result, nil
	}
	if s.Action == "delete" {
		var next []plan.Item
		for _, candidate := range r.Steps {
			if candidate.Host == i.Host && candidate.Target == i.Target && candidate.Want != nil && candidate.Type != i.Type && !candidate.Alternative {
				next = append(next, candidate.Item)
			}
		}
		if len(next) > 0 {
			c.state.Migrations[plan.Group(i.Target, i.Host)] = next
		}
	}
	i.Attempt = rand.Text()
	i.Action = s.Action
	i.Observed = s.Seen
	i.ObservedAt = time.Now().UTC()
	i.Last = pub.Result{Status: pub.Unknown}
	c.state.Inventory[k] = i
	if err := c.save(); err != nil {
		return pub.Result{}, err
	}
	result = send()
	if s.MemberID != "" && result.ID != "" && result.ID != s.MemberID {
		i.Last = pub.Result{Status: pub.Conflict, Reason: "receipt does not match selected member"}
		c.state.Inventory[k] = i
		return i.Last, c.save()
	}
	if result.ID != "" {
		i.RemoteID = result.ID
	}
	if result.Status == pub.Written || result.Status == pub.Unknown {
		before := result
		result = c.readback(ctx, &i, result)
		if result.Status == pub.Conflict {
			i.Last = before
			c.state.Inventory[k] = i
			return result, c.save()
		}
	}
	i.Last = result
	if result.Status == pub.Verified && i.Want == nil {
		delete(c.state.Inventory, k)
	} else {
		c.state.Inventory[k] = i
	}
	return result, c.save()
}

// Settle the exact dispatched operation, independently of the next plan.
func (c *Engine) readback(ctx context.Context, i *plan.Item, result pub.Result) pub.Result {
	a := c.adapters[i.Target]
	scope, err := a.Scope(ctx)
	if err != nil || scope != c.state.Scopes[i.Target] {
		result.Reason = "readback identity unavailable"
		return result
	}
	view, err := a.Read(ctx, i.Host)
	if err != nil || view.Pending {
		result.Reason = "readback pending"
		return result
	}
	if view.Conflict != "" {
		return pub.Result{Status: pub.Conflict, Reason: "conflicting readback"}
	}
	var found *pub.Member
	for _, m := range view.Members {
		if i.RemoteID != "" && m.ID == i.RemoteID || i.Proof != "" && m.Proof == i.Proof {
			if found != nil || m.ID == "" || i.RemoteID != "" && i.RemoteID != m.ID || i.Proof != "" && m.Proof != "" && i.Proof != m.Proof {
				return pub.Result{Status: pub.Conflict, Reason: "ownership changed during readback"}
			}
			found = &m
		}
	}
	if i.Want == nil && found == nil {
		return pub.Result{Status: pub.Verified}
	}
	if found != nil && i.Want != nil && found.Value == *i.Want {
		i.RemoteID = found.ID
		i.Confirmed = i.Want
		i.Observed = view
		i.Action = ""
		return pub.Result{Status: pub.Verified, ID: found.ID}
	}
	result.Reason = "expected state or ownership unverified"
	return result
}
func receipt(s plan.Step, result pub.Result) *plan.Receipt {
	key := s.Key()
	if s.RRset != "" {
		key = s.RRset
	}
	return &plan.Receipt{Step: key, Action: s.Action, Result: result}
}

type executionError struct{ *plan.Receipt }

func (e executionError) Error() string {
	return fmt.Sprintf("%s %s: %s: %s", e.Step, e.Action, e.Result.Status, e.Result.Reason)
}
func reportFailure(s plan.Step, result pub.Result) {
	// Publisher responses may contain arbitrary text. Log a controlled
	// classification; detailed evidence remains in the local inventory.
	log.Printf("publication target=%s object=%s action=%s status=%q reason=operation_incomplete", s.Target, s.Key(), s.Action, result.Status)
}
