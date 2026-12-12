package controller

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sync"
	"time"

	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
)

type faultKey struct {
	target, host, stage string
	connection          [32]byte
}

func keyFor(id, h, stage string, a pub.Adapter) faultKey {
	k := faultKey{target: id, host: h, stage: stage}
	if b, ok := a.(interface{ Connection() [32]byte }); ok {
		k.connection = b.Connection()
	} else {
		k.connection = pub.Connection(fmt.Sprintf("%T:%p", a, a))
	}
	return k
}

type fault struct {
	Count        int
	Next, Logged time.Time
	Status       pub.Outcome
	Recovery     pub.Recovery
	Code         int
	ReviewInput  string
	Cause        string
}
type resolveKey struct{}
type freshKey struct{}
type probe struct {
	serial uint64
	done   chan struct{}
	scope  string
	lookup func(string) (pub.View, error)
	err    error
}
type monitor struct {
	sync.Mutex
	gates            sync.Map
	serial           uint64
	now              func() time.Time
	faults           map[faultKey]fault
	probes           map[faultKey]*probe
	permissionChecks map[faultKey]time.Time
	observed         map[faultKey]time.Time
}

func (m *monitor) gate(scope string) *sync.RWMutex {
	lock, _ := m.gates.LoadOrStore(scope, new(sync.RWMutex))
	return lock.(*sync.RWMutex)
}

func newMonitor() *monitor {
	return &monitor{permissionChecks: map[faultKey]time.Time{}, now: time.Now, faults: map[faultKey]fault{}, probes: map[faultKey]*probe{}, observed: map[faultKey]time.Time{}}
}
func (m *monitor) blocked(k faultKey) bool {
	m.Lock()
	defer m.Unlock()
	return m.now().Before(m.faults[k].Next)
}
func (m *monitor) record(k faultKey, status pub.Outcome, recovery pub.Recovery) {
	m.recordResult(k, pub.Result{Status: status, Recovery: recovery})
}
func (m *monitor) recordResult(k faultKey, r pub.Result) { m.recordCause(k, r, "") }
func (m *monitor) probeFailure(k faultKey, err error) {
	cause := "observation unavailable"
	var network net.Error
	switch {
	case errors.Is(err, errScopeChanged):
		cause = "physical scope changed"
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &network) && network.Timeout():
		cause = "observation timed out"
	case k.stage == "identity":
		cause = "identity unconfirmed"
	}
	m.recordCause(k, pub.Result{Status: pub.Rejected, Recovery: pub.Retry}, cause)
}
func (m *monitor) recordCause(k faultKey, r pub.Result, cause string) {
	status, recovery := r.Status, r.Recovery
	m.Lock()
	defer m.Unlock()
	now := m.now().UTC()
	f := m.faults[k]
	if status == pub.Verified {
		if f.Count > 0 {
			log.Printf("publication target=%s host=%s stage=%s recovered after=%d", k.target, k.host, k.stage, f.Count)
			delete(m.faults, k)
		}
		if k.stage == "read" {
			probe := k
			probe.stage = "permission"
			if _, ok := m.permissionChecks[probe]; ok {
				m.permissionChecks[probe] = now.Add(time.Minute)
			}
			m.observed[faultKey{target: k.target, connection: k.connection}] = now
		}
		return
	}
	changed := f.Status != status || f.Recovery != recovery || f.Code != r.Code || f.Cause != cause
	f.Cause = cause
	f.Code = r.Code
	f.ReviewInput = r.ReviewInput
	f.Count++
	f.Status = status
	f.Recovery = recovery
	if recovery == pub.Retry {
		f.Next = now.Add(min(time.Minute, 5*time.Second<<min(4, f.Count-1)))
	} else {
		f.Next = time.Time{}
	}
	if changed || now.Sub(f.Logged) >= time.Minute {
		log.Printf("publication target=%s host=%s stage=%s status=%q recovery=%s code=%d cause=%q count=%d", k.target, k.host, k.stage, status, recovery, r.Code, cause, f.Count)
		f.Logged = now
	}
	m.faults[k] = f
}

var errScopeChanged = errors.New("physical scope changed")
var errBackoff = errors.New("target awaiting retry")

// Concurrent reload and reconcile share one identity check. Only failures
// survive the probe, never successful write authorization.
func (m *monitor) identity(ctx context.Context, id string, a pub.Adapter, expected string) *probe {
	k := keyFor(id, "", "identity", a)
	m.Lock()
	// An invalidated dependency needs a request started after invalidation.
	// Drain older probes before considering coalescing with a newer one.
	if ctx.Value(freshKey{}) == true {
		if prior := m.probes[k]; prior != nil {
			m.Unlock()
			select {
			case <-prior.done:
			case <-ctx.Done():
				return &probe{err: ctx.Err()}
			}
			m.Lock()
		}
	}
	// An explicit administrator resolution requires fresh evidence even during automatic backoff.
	if m.now().Before(m.faults[k].Next) && ctx.Value(resolveKey{}) != id {
		m.serial++
		p := &probe{serial: m.serial, err: errBackoff}
		m.Unlock()
		return p
	}
	if p := m.probes[k]; p != nil {
		m.Unlock()
		select {
		case <-p.done:
			return p
		case <-ctx.Done():
			return &probe{err: ctx.Err()}
		}
	}
	m.serial++
	p := &probe{serial: m.serial, done: make(chan struct{})}
	m.probes[k] = p
	m.Unlock()
	if b, ok := a.(pub.Snapshotter); ok {
		p.scope, p.lookup, p.err = b.Snapshot(ctx)
	} else {
		p.scope, p.err = a.Scope(ctx)
	}
	if p.err == nil && p.scope == "" {
		p.err = errors.New("empty scope")
	}
	if p.err == nil && expected != "" && p.scope != expected {
		p.err = errScopeChanged
	}
	if ctx.Err() == nil {
		if p.err != nil {
			m.probeFailure(k, p.err)
		} else {
			m.record(k, pub.Verified, "")
		}
	}
	m.Lock()
	delete(m.probes, k)
	close(p.done)
	m.Unlock()
	return p
}

func (c *Engine) writeKey(s plan.Step) faultKey {
	key := s.Key()
	if s.RRset != "" {
		key = s.RRset
	}
	return keyFor(s.Target, key, "write", c.adapters[s.Target])
}
func (c *Engine) paused(s plan.Step) bool {
	if s.Action == "forget" {
		return false
	}
	if s.Last.Recovery == pub.Permission {
		return true
	}
	k := c.writeKey(s)
	c.health.Lock()
	fault := c.health.faults[k]
	waiting := c.health.now().Before(fault.Next)
	c.health.Unlock()
	if waiting {
		return true
	}
	if fault.ReviewInput == "" && s.Last.ReviewInput == "" {
		return false
	}
	current := reviewInput(s)
	return current == fault.ReviewInput || current == s.Last.ReviewInput
}

// Exclude the random attempt and generated proof. Only a new desired
// state, grant, observation or connection may clear a rejected input.
func reviewInput(s plan.Step) string {
	i := plan.Item{Intent: s.Intent, Action: s.Action, Observed: s.Seen}
	if s.RRset == "" {
		i.Slot = s.Slot
		i.Want = s.Want
		i.RemoteID = s.MemberID
	}
	return s.PolicyDigest + "/" + i.Confirmation()
}
func classified(r pub.Result) pub.Result {
	if r.Recovery == "" {
		switch r.Status {
		case pub.Unknown, pub.Written:
			r.Recovery = pub.Reobserve
		case pub.Rejected, pub.Conflict:
			r.Recovery = pub.Review
		}
	}
	return r
}
func (c *Engine) outcome(s plan.Step, r pub.Result) {
	r = classified(r)
	if r.Recovery == pub.Review && r.Status == pub.Rejected {
		r.ReviewInput = reviewInput(s)
	}
	c.health.recordResult(c.writeKey(s), r)
	if r.Recovery == pub.Permission || r.Status == pub.Verified && s.Last.Recovery == pub.Permission {
		k := keyFor(s.Target, s.Host, "permission", c.adapters[s.Target])
		c.health.Lock()
		if r.Status == pub.Verified {
			delete(c.health.permissionChecks, k)
		} else {
			c.health.permissionChecks[k] = c.health.now().Add(time.Minute)
		}
		c.health.Unlock()
	}
}
func (c *Engine) recovery(r *plan.Report) {
	for j := range r.Steps {
		s := &r.Steps[j]
		old := c.state.Inventory[s.Key()]
		if old.Last.Recovery == pub.Permission && old.Last.Status == pub.Rejected && s.Action != "none" {
			s.Last = old.Last
			s.PolicyDigest += "/permission/" + old.Attempt
			if executable(s.Action) || s.Action == "adopt" {
				s.Reason = "repair write permission and confirm a fresh plan"
			}
		}
	}
}

// RetryDue avoids rebuilding an unchanged offline configuration on every
// heartbeat. A changed candidate always goes through Configure separately.
func (c *Engine) RetryDue(offline []string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, id := range offline {
		if !c.health.blocked(keyFor(id, "", "identity", c.connections[id])) {
			return true
		}
	}
	return false
}
