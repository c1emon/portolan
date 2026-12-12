package controller

import (
	"context"
	"crypto/rand"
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

// Persist the precise authorization and both possible observations before
// dispatch. A receipt without verified readback leaves the images intact.
func (c *Engine) mutateDNS(ctx context.Context, s plan.Step, r plan.Report) (pub.Result, error) {
	adapter, ok := c.adapters[s.Target].(pub.MarkerAdapter)
	if !ok {
		return pub.Result{}, fmt.Errorf("target %s lacks DNS ownership support", s.Target)
	}
	i := s.Item
	before := i.Confirmed
	after := i.Want
	selected := ""
	if s.Action == "create" || s.Action == "adopt" {
		i.Proof = rand.Text()
		i.RemoteID = ""
		before = nil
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
	if s.Action == "adopt" && selected == "" {
		return pub.Result{}, fmt.Errorf("missing DNS adoption candidate")
	}
	i.PendingWrite = &plan.Mutation{Before: before, After: after, Selected: selected, Authorization: Confirmation(s), Keys: []string{i.Key()}}
	i.Action = s.Action
	i.Observed = s.Seen
	i.ObservedAt = time.Now().UTC()
	i.Last = pub.Result{Status: pub.Unknown}
	c.state.Inventory[i.Key()] = i
	if err := c.save(); err != nil {
		return pub.Result{}, err
	}
	change := pub.Change{Host: i.Host, ID: s.MemberID, Proof: i.Proof, Before: s.Seen, Want: after, Approved: map[string]*pub.Value{i.Proof: after}}
	send := adapter.Write
	if s.Action == "adopt" {
		send = adapter.Adopt
	}
	result := send(ctx, change)
	i.Last = result
	switch result.Status {
	case pub.Verified:
		i.Confirmed = after
		i.RemoteID = i.Proof
		i.Absent = after == nil
		i.PendingWrite = nil
	case pub.Conflict, pub.Rejected:
		i.Confirmed = before
		i.Absent = before == nil
		i.PendingWrite = nil
	}
	c.state.Inventory[i.Key()] = i
	return result, c.save()
}
