package controller

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
)

type probeTarget struct {
	localTarget
	calls  int
	online bool
}

func (a *probeTarget) Scope(context.Context) (string, error) {
	a.calls++
	if a.online {
		return "zone", nil
	}
	return "", errors.New("sensitive-response")
}
func TestSharedBackoff(t *testing.T) {
	now := time.Unix(1000, 0)
	m := newMonitor()
	m.now = func() time.Time { return now }
	a := new(probeTarget)
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)
	for j, delay := range []int{5, 10, 20, 40, 60, 60} {
		for range 4 {
			m.identity(t.Context(), "edge", a, "zone")
			m.observe(newRound(t.Context()), "edge", a, "zone")
		}
		if a.calls != j+1 {
			t.Fatal(a.calls)
		}
		now = now.Add(time.Duration(delay)*time.Second - time.Nanosecond)
		if m.identity(t.Context(), "edge", a, "zone").err != errBackoff {
			t.Fatal("early retry")
		}
		now = now.Add(time.Nanosecond)
	}
	a.online = true
	if m.identity(t.Context(), "edge", a, "zone").err != nil || len(m.faults) != 0 {
		t.Fatal("recovery")
	}
	if strings.Contains(logs.String(), "sensitive") || !strings.Contains(logs.String(), "recovered after=6") || strings.Count(logs.String(), "status=") != 3 {
		t.Fatal("unexpected aggregation")
	}
	k := keyFor("edge", "object", "write", a)
	m.record(k, pub.Rejected, pub.Permission)
	m.record(k, pub.Rejected, pub.Permission)
	m.record(k, pub.Unknown, pub.Reobserve)
	m.identity(t.Context(), "edge", a, "zone")
	if m.faults[k].Count != 3 || strings.Count(logs.String(), "stage=write") != 2 {
		t.Fatal("object failure lost")
	}
}

func TestTransientWriteGate(t *testing.T) {
	now := time.Unix(10, 0)
	c := &Engine{health: newMonitor(), adapters: map[string]pub.Adapter{"a": new(localTarget)}}
	c.health.now = func() time.Time { return now }
	s := plan.Step{Item: plan.Item{Intent: plan.Intent{Target: "a", Host: "one", Type: "A"}}}
	for _, reason := range []string{"preflight timeout", "rate limited"} {
		c.outcome(s, pub.Result{Status: pub.Rejected, Recovery: pub.Retry, Reason: reason})
		other := s
		other.Host = "other"
		if !c.paused(s) || c.paused(other) {
			t.Fatal("retry isolation")
		}
		now = now.Add(5 * time.Second)
		if c.paused(s) {
			t.Fatal("retry overdue")
		}
		c.outcome(s, pub.Result{Status: pub.Verified})
	}
	if pub.HTTPRecovery(429) != pub.Retry || pub.HTTPRecovery(403) != pub.Permission {
		t.Fatal("HTTP classification")
	}
}

func TestUnexpectedScopeAndReasonChange(t *testing.T) {
	m := newMonitor()
	a := &probeTarget{online: true}
	for range 3 {
		if m.identity(t.Context(), "edge", a, "different").err == nil {
			t.Fatal("unexpected scope accepted")
		}
	}
	if a.calls != 1 {
		t.Fatal("scope mismatch not throttled")
	}
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)
	k := keyFor("edge", "test", "write", a)
	for _, code := range []int{0, 429, 429} {
		m.recordResult(k, pub.Result{Status: pub.Rejected, Recovery: pub.Retry, Code: code, Reason: "private"})
	}
	if strings.Count(logs.String(), "stage=write") != 2 || !strings.Contains(logs.String(), "code=429") || strings.Contains(logs.String(), "private") {
		t.Fatal("cause transition")
	}
}

func TestFreshDependencyDoesNotJoinOldSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newMonitor()
		a := new(snapshotTarget)
		k := keyFor("edge", "", "identity", a)
		old := &probe{done: make(chan struct{}), scope: "zone"}
		m.probes[k] = old
		fresh := make(chan *probe, 1)
		go func() { fresh <- m.identity(context.WithValue(t.Context(), freshKey{}, true), "edge", a, "zone") }()
		synctest.Wait()
		m.Lock()
		delete(m.probes, k)
		close(old.done)
		m.Unlock()
		if got := <-fresh; got == old || got.err != nil || a.calls != 1 {
			t.Fatal("reused invalidated snapshot")
		}
	})
}
func TestProbeReasonTransition(t *testing.T) {
	m := newMonitor()
	k := faultKey{target: "edge", stage: "identity"}
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)
	m.probeFailure(k, context.DeadlineExceeded)
	m.probeFailure(k, errScopeChanged)
	if !strings.Contains(logs.String(), "physical scope changed") || !strings.Contains(logs.String(), "observation timed out") {
		t.Fatal("reason transition missing")
	}
}
