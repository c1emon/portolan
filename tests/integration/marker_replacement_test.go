package integration

import (
	"context"
	"slices"
	"testing"

	pub "github.com/c1emon/portolan/internal/publisher"
)

type rejectReplacement struct {
	*markerTarget
	address string
	denials int
}

func (a *rejectReplacement) Write(ctx context.Context, c pub.Change) pub.Result {
	if c.Want != nil && c.Want.Data == a.address {
		a.denials++
		return pub.Result{Status: pub.Rejected, Reason: "replacement denied"}
	}
	return a.markerTarget.Write(ctx, c)
}

func TestMarkerRetainAddressesUntilReplacementVerified(t *testing.T) {
	for _, replacement := range []string{"2001:db8::3", "192.0.2.3"} {
		t.Run(replacement, func(t *testing.T) {
			l, target := markerLab(t)
			a := &rejectReplacement{markerTarget: target, address: replacement}
			l.ad["internal"] = a
			l.configure()
			d := route()
			d.Addresses = []string{"192.0.2.1", "192.0.2.2"}
			l.accept(snap(1, d))
			l.run()
			before := slices.Clone(a.records[host])
			if len(before) != 2 {
				t.Fatal("expected two initial A records")
			}

			d.Addresses = []string{replacement}
			l.accept(snap(2, d))
			for attempt := 1; attempt <= 2; attempt++ {
				l.run()
				if a.denials != attempt || !slices.Equal(before, a.records[host]) {
					t.Fatalf("attempt %d: lost addresses after rejected replacement: %v", attempt, a.records[host])
				}
				l.restart()
			}
			a.address = ""
			l.run()
			if len(a.records[host]) != 1 || a.records[host][0].Data != replacement || a.records[host][0].Proof == "" {
				t.Fatal("replacement did not converge after authorization", a.records[host])
			}
		})
	}
}

func TestMarkerShrinkBeforeSharedTTLUpdate(t *testing.T) {
	l, a := markerLab(t)
	d := route()
	d.Addresses = []string{"192.0.2.1", "192.0.2.2", "192.0.2.3"}
	l.accept(snap(1, d))
	l.run()
	d.Addresses = d.Addresses[1:]
	l.accept(snap(2, d))
	ttlPolicy(l, "auto", 120)
	l.run()
	if len(a.records[host]) != 2 || a.writes != 5 || len(a.last.Approved) != 2 {
		t.Fatal("expected one retirement followed by one group update", a.records[host], a.writes)
	}
	for _, m := range a.records[host] {
		if m.TTL != 120 || !slices.Contains(d.Addresses, m.Data) {
			t.Fatal("unexpected surviving member", m)
		}
	}
}
