package controller

import (
	"context"
	"crypto/rand"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
)

// Called with mu held. No reservation exists while preparing a write.
// Re-plan after blocking preflight so both dependencies and the selected
// target must still match the original approval.
func (c *Engine) prepare(ctx context.Context, s plan.Step, planBefore plan.Report, change pub.Change) (func() pub.Result, pub.Result) {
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
	expected := c.state.Scopes[s.Target]
	c.mu.Unlock()
	gate := c.health.gate(expected)
	gate.RLock()
	send, result := preflight.Prepare(ctx, change, s.Action == "adopt")
	if _, shared := a.(pub.Snapshotter); !shared && send != nil {
		p := c.health.identity(ctx, s.Target, a, expected)
		if p.err != nil || p.scope != expected {
			send = nil
			result = pub.Result{Status: pub.Rejected, Recovery: pub.Retry, Reason: "identity unavailable"}
		}
	}
	gate.RUnlock()
	c.mu.Lock()
	if send == nil && generation == c.configRevision {
		return nil, result
	}
	if generation != c.configRevision {
		invalidate(ctx, s.Target, "")
	}
	for _, g := range s.CNAMEChecks {
		target, host, _ := strings.Cut(g, "/")
		invalidate(ctx, target, host)
	}
	// A retiring member may have a different entrance from its replacements.
	for _, member := range planBefore.Steps {
		if member.Host == s.Host && member.Target == s.Target && member.DependsOn != "" {
			invalidate(ctx, member.DependsOn, "")
		}
	}
	for _, ref := range s.Refs {
		if ref.RequireBackend || s.Type == "SNI" && len(s.Replacements) > 0 && s.Want == nil {
			for _, d := range planBefore.Steps {
				if d.Host == ref.CNAME || d.Host == s.Host && d.Target != s.Target {
					invalidate(ctx, d.Target, d.Host)
				}
			}
		}
	}
	r := c.calculate(context.WithValue(ctx, freshKey{}, true))
	if !c.allowed(ctx) {
		return nil, pub.Result{Status: pub.Conflict, Reason: "authorization revoked"}
	}
	for _, now := range r.Steps {
		if now.Key() == s.Key() && now.Action == s.Action && dependencies(now, r) && Confirmation(now) == Confirmation(s) {
			// A stable scope does not imply the same endpoint or credentials.
			if generation != c.configRevision && (send == nil || keyFor(s.Target, "", "", a) != keyFor(s.Target, "", "", c.adapters[s.Target])) {
				goto retry
			}
			return send, pub.Result{}
		}
	}
	return nil, pub.Result{Status: pub.Conflict, Reason: "confirmation expired during preflight"}
}

func (c *Engine) execute(ctx context.Context, s plan.Step, r plan.Report) (pub.Result, error) {
	k := s.Key()
	if s.IsSettlement() && len(s.Seen.Members) == 1 {
		// The previous operation ended without changing the managed record.
		// Preserve ownership. A retry requires its own fresh authorization.
		old := c.state.Inventory[k]
		old.PendingWrite = nil
		if s.Action == "confirm-update" {
			old.Want = old.Confirmed
		}
		old.Action = ""
		old.Last = pub.Result{Status: pub.Verified, ID: old.RemoteID}
		old.Observed, old.ObservedAt = s.Seen, time.Now().UTC()
		c.state.Inventory[k] = old
		c.outcome(s, old.Last)
		return old.Last, c.save()
	}
	if s.Action == "forget" || s.Action == "confirm-delete" {
		c.outcome(s, pub.Result{Status: pub.Verified})
		delete(c.state.Inventory, k)
		return pub.Result{Status: pub.Verified}, c.save()
	}
	if s.IsSettlement() {
		return pub.Result{Status: pub.Conflict, Reason: "missing managed record"}, nil
	}
	if c.platform.Targets[s.Target].Type == "rfc2136" {
		return c.mutateDNS(ctx, s, r)
	}
	i := s.Item
	if s.Action == "create" {
		i.Proof = rand.Text()
		i.RemoteID = ""
	}
	send, release, result := c.ready(ctx, s, r, pub.Change{Host: i.Host, ID: s.MemberID, Proof: i.Proof, Before: s.Seen, Want: i.Want})
	if send == nil {
		return result, nil
	}
	defer release()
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
	a, scope := c.adapters[i.Target], c.state.Scopes[i.Target]
	conflicting := false
	result = c.dispatch(ctx, s, func() pub.Result {
		out := send()
		if (out.Status == pub.Written || out.Status == pub.Unknown) && (s.MemberID == "" || out.ID == "" || out.ID == s.MemberID) {
			if out.ID != "" {
				i.RemoteID = out.ID
			}
			verified := c.health.readback(ctx, a, scope, &i, out)
			if verified.Status == pub.Conflict {
				i.Last = out
				conflicting = true
			}
			return verified
		}
		return out
	})
	current := c.state.Inventory[k]
	if current.Attempt != i.Attempt {
		return result, fmt.Errorf("operation evidence changed")
	}
	i.Refs = current.Refs
	i.Replacements = current.Replacements
	if conflicting {
		c.state.Inventory[k] = i
		return result, c.save()
	}
	if s.MemberID != "" && result.ID != "" && result.ID != s.MemberID {
		i.Last = pub.Result{Status: pub.Conflict, Reason: "receipt does not match selected member"}
		c.state.Inventory[k] = i
		return i.Last, c.save()
	}
	if result.ID != "" {
		i.RemoteID = result.ID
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
func (m *monitor) readback(ctx context.Context, a pub.Adapter, expected string, i *plan.Item, result pub.Result) pub.Result {
	// Never join a probe started before dispatch, including a reload GET.
	var view pub.View
	var scope string
	var err error
	if b, ok := a.(pub.Snapshotter); ok {
		var lookup func(string) (pub.View, error)
		scope, lookup, err = b.Snapshot(ctx)
		if err == nil && scope == expected {
			view, err = lookup(i.Host)
		}
	} else {
		scope, err = a.Scope(ctx)
		if err == nil && scope == expected {
			view, err = a.Read(ctx, i.Host)
		}
	}
	if scope != expected {
		result.Reason = "readback identity unavailable"
		return result
	}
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
		// Absence alone does not prove that an unknown deletion terminated.
		if i.Type == "CNAME" && result.Status == pub.Unknown {
			result.Reason = "CNAME deletion awaiting terminal receipt"
			return result
		}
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
	return &plan.Receipt{Step: key, Action: s.Action, Result: classified(result)}
}

type executionError struct{ *plan.Receipt }

func (e executionError) Error() string {
	return fmt.Sprintf("%s %s: %s: %s", e.Step, e.Action, e.Result.Status, e.Result.Reason)
}

// The final cancellation check linearizes dispatch under mu. Nothing waits for
// transport or readback under the state lock. The caller settles either
// outcome against the durable attempt before releasing mu.
func (c *Engine) dispatch(ctx context.Context, s plan.Step, send func() pub.Result) pub.Result {
	scope := c.state.Scopes[s.Target]
	key := c.writeKey(s)
	if c.beforeSend != nil {
		c.beforeSend()
	}
	if !c.allowed(ctx) {
		return pub.Result{Status: pub.Rejected, Reason: "not dispatched"}
	}
	c.busy[scope] = true
	c.epoch[s.Target]++
	c.revision++
	c.mu.Unlock()
	result := func() pub.Result { defer c.mu.Lock(); return send() }()
	delete(c.busy, scope)
	c.epoch[s.Target]++
	c.revision++
	if key != c.writeKey(s) && (result.Status == pub.Rejected || result.Status == pub.Conflict) {
		// Keep the old operation receipt without charging the new connection.
		c.health.recordResult(key, classified(result))
		result.Recovery = pub.Reobserve
		return result
	}
	if result.Recovery == pub.Review {
		result.ReviewInput = reviewInput(s)
	}
	c.outcome(s, result)
	return classified(result)
}

// Drain earlier readers outside mu. If we had to wait, repeat the checks
// against current inputs. An unrelated revision alone cannot revoke a step.
func (c *Engine) ready(ctx context.Context, s plan.Step, r plan.Report, ch pub.Change) (func() pub.Result, func(), pub.Result) {
	for c.allowed(ctx) && c.storageErr == nil {
		send, result := c.prepare(ctx, s, r, ch)
		if send == nil {
			if result.Status == pub.Rejected && c.allowed(ctx) {
				c.outcome(s, result)
			}
			return nil, nil, result
		}
		gate := c.health.gate(c.state.Scopes[s.Target])
		if !gate.TryLock() {
			c.mu.Unlock()
			gate.Lock()
			gate.Unlock()
			c.mu.Lock()
			invalidate(ctx, s.Target, "")
			if !stillSelected(c.calculate(ctx), s) {
				break
			}
			continue
		}
		// Cloudflare has no conditional mutation. Re-read the entire name
		// after all identity and dependency I/O, immediately before committing.
		if c.platform.Targets[s.Target].Type == "cloudflare" {
			a, rev := c.adapters[s.Target], c.revision
			c.mu.Unlock()
			v, err := a.Read(ctx, s.Host)
			c.mu.Lock()
			if rev != c.revision {
				// The gate is held. Re-check current grants and dependencies
				// from this round without joining another remote wait.
				local := *ctx.Value(roundKey{}).(*round)
				local.local = true
				if !stillSelected(c.observe(context.WithValue(ctx, roundKey{}, &local)), s) {
					gate.Unlock()
					if !stillSelected(c.calculate(ctx), s) {
						break
					}
					continue
				}
			}
			if err != nil {
				gate.Unlock()
				result := pub.Result{Status: pub.Rejected, Recovery: pub.Retry, Reason: "preflight unavailable"}
				if c.allowed(ctx) {
					c.outcome(s, result)
				}
				return nil, nil, result
			}
			if !reflect.DeepEqual(v, s.Seen) {
				gate.Unlock()
				return nil, nil, pub.Result{Status: pub.Conflict, Reason: "observation changed"}
			}

		}
		if c.allowed(ctx) && c.storageErr == nil {
			return send, gate.Unlock, pub.Result{}
		}
		gate.Unlock()
	}
	return nil, nil, pub.Result{Status: pub.Rejected, Reason: "not dispatched"}
}

func stillSelected(r plan.Report, s plan.Step) bool {
	for _, now := range r.Steps {
		if now.Key() == s.Key() && now.Action == s.Action && dependencies(now, r) && Confirmation(now) == Confirmation(s) {
			return true
		}
	}
	return false
}
