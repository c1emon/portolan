package integration

import (
	"slices"
	"strings"
	"testing"

	"github.com/c1emon/portolan/internal/plan"
)

func TestMarkerInvalidTargetHoldsOnlyItsOwnInventory(t *testing.T) {
	l, a := markerLab(t)
	d := route()
	d.Host = "example.com"
	l.accept(snap(1, d))
	l.run()
	original := slices.Clone(a.records[d.Host])
	if len(original) != 2 {
		t.Fatal("missing original dual-stack publication")
	}
	l.policy(func(p *plan.Policy) {
		p.Targets["internal"] = plan.Options{Record: &plan.Record{Mode: "cname", Target: "alias.example.net"}}
	})
	d.Addresses = []string{"192.0.2.99"}
	l.accept(snap(2, d))
	l.restart()
	r := l.run()
	if !strings.Contains(strings.Join(r.Issues, " "), "target internal: RFC 2136 zone apex") {
		t.Fatal("missing target-specific error", r.Issues)
	}
	if !slices.Equal(a.records[d.Host], original) || a.writes != 2 {
		t.Fatal("invalid target changed prior records")
	}
	if l.step("internal", "A").Action != "conflict" || l.step("internal", "AAAA").Action != "conflict" {
		t.Fatal("failed to hold prior inventory")
	}
	if l.targets["edge"].records[d.Host][0].Data != "192.0.2.99:443" {
		t.Fatal("independent entrance did not update")
	}
	l.policy(func(p *plan.Policy) { p.Targets["internal"] = plan.Options{} })
	l.run()
	if len(a.records[d.Host]) != 1 || a.records[d.Host][0].Data != "192.0.2.99" || a.records[d.Host][0].Proof == "" {
		t.Fatal("unable to resume management")
	}
}

func TestMarkerOverlongOwnerDoesNotBlockOtherTargets(t *testing.T) {
	l, a := markerLab(t)
	d := route()
	d.Host = strings.Repeat("aaa.", 59) + "example.com"
	l.accept(snap(1, d))
	r := l.run()
	if !strings.Contains(strings.Join(r.Issues, " "), "target internal: RFC 2136 marker name too long") || a.writes != 0 {
		t.Fatal("missing marker error", r.Issues)
	}
	if l.targets["edge"].writes != 1 || l.targets["public"].writes != 1 {
		t.Fatal("valid targets blocked by marker length")
	}
}

func TestMarkerInvalidDestinationBlocksTransfer(t *testing.T) {
	l, a := markerLab(t)
	d := route()
	d.Host = "example.com"
	l.accept(snap(1, d))
	l.run()
	l.cfg.Platform.Policies["invalid"] = plan.Policy{Mode: "auto", Targets: map[string]plan.Options{
		"edge":     {},
		"internal": {Record: &plan.Record{Mode: "cname", Target: "alias.example.net"}},
	}}
	l.bind("other", d.Gateway, "invalid")
	other := snap(1, d)
	other.Source = "other"
	l.accept(other)
	entry := plan.Logical(plan.Claim{Source: "sea", Declaration: d})
	err := l.engine.Transfer(l.ctx, entry, "sea", "other")
	if err == nil || !strings.Contains(err.Error(), "zone apex") {
		t.Fatal("transfer accepted a partially valid destination", err)
	}
	if stateOf(t, l).Owners[entry] != "" || a.writes != 2 {
		t.Fatal("failed transfer changed ownership")
	}
}
