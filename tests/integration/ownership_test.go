package integration

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
)

func TestOnlyAuthorizedDeclarationsCompete(t *testing.T) {
	l := setup(t)
	d := route()
	l.accept(snap(1, d))
	l.run()

	other := snap(1, d)
	other.Source = "other"
	l.accept(other)
	d.Addresses = []string{"192.0.2.10"}
	l.accept(snap(2, d))
	r := l.run()
	if len(r.Issues) == 0 || l.targets["edge"].records[host][0].Data != "192.0.2.10:443" {
		t.Fatal("unbound source blocked the authorized update", r)
	}

	l.bind(other.Source, d.Gateway, "sea-edge")
	other.Version++
	other.Ready[0].Policy = "forbidden"
	l.accept(other)
	l.targets["edge"].records[host] = nil
	l.run()
	if l.step("edge", "SNI").Action != "none" {
		t.Fatal("forbidden policy blocked drift repair")
	}
	other.Version++
	other.Ready[0].Policy = "sea-edge"
	l.accept(other)
	if l.step("edge", "SNI").Action != "conflict" {
		t.Fatal("two authorized sources must still compete")
	}
}

func TestTransferRequiresUsableDestination(t *testing.T) {
	for _, reason := range []string{"waiting", "unbound", "forbidden", "retired"} {
		t.Run(reason, func(t *testing.T) {
			l := setup(t)
			d := route()
			entry := plan.Logical(plan.Claim{Source: "sea", Declaration: d})
			l.accept(snap(1, d))
			l.run()
			other := snap(1, d)
			other.Source = "other"
			if reason == "retired" {
				l.cfg.Platform.Policies["old"] = plan.Policy{Mode: "auto", Retired: true}
				l.bind(other.Source, d.Gateway, "old")
			} else if reason != "unbound" {
				l.bind(other.Source, d.Gateway, "sea-edge")
			}
			if reason == "forbidden" {
				other.Ready[0].Policy = "forbidden"
			}
			l.accept(other)
			if reason == "waiting" {
				other.Version++
				other.Ready = nil
				other.Waiting = []p.Pending{{Ref: d.Ref, Reason: "status missing"}}
				l.accept(other)
			}

			if err := l.engine.Transfer(l.ctx, entry, "sea", other.Source); err == nil {
				t.Fatal("accepted unusable destination")
			}
			l.run()
			if len(l.targets["edge"].records[host]) != 1 || len(l.targets["public"].records[host]) != 1 {
				t.Fatal("rejected transfer must preserve the existing publication")
			}
		})
	}
}

func TestTransferHoldsOldInventoryAndAllowsExplicitReturn(t *testing.T) {
	l := setup(t)
	d := route()
	entry := plan.Logical(plan.Claim{Source: "sea", Declaration: d})
	l.accept(snap(1, d))
	l.run()
	l.bind("other", d.Gateway, "sea-edge")
	other := snap(1, d)
	other.Source = "other"
	l.accept(other)
	if err := l.engine.Transfer(l.ctx, entry, "sea", other.Source); err != nil {
		t.Fatal(err)
	}

	// Between transfer and reconciliation, the stored target references still
	// name the old owner. Retain those objects while the new route is pending.
	other.Version++
	other.Ready = nil
	other.Waiting = []p.Pending{{Ref: d.Ref, Reason: "status missing"}}
	l.accept(other)
	l.restart()
	l.run()
	if len(l.targets["edge"].records[host]) != 1 || len(l.targets["public"].records[host]) != 1 {
		t.Fatal("lost previous publication while waiting for new owner")
	}

	other.Version++
	other.Waiting = nil
	l.accept(other)
	l.run()
	if len(l.targets["edge"].records[host]) != 0 {
		t.Fatal("old source automatically took ownership")
	}
	l.restart()
	if err := l.engine.Transfer(l.ctx, entry, "unrelated", "sea"); err == nil {
		t.Fatal("accepted transfer from incorrect persisted owner")
	}
	if err := l.engine.Transfer(l.ctx, entry, other.Source, "sea"); err != nil {
		t.Fatal("explicit return after owner withdrawal", err)
	}
	l.run()
	if l.step("edge", "SNI").Action != "none" {
		t.Fatal("explicit return did not restore the authorized source")
	}
}

func TestManualDeleteCompletesAfterVerifiedReadback(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		t.Run(map[bool]string{false: "immediate", true: "after-restart"}[delayed], func(t *testing.T) {
			l := setup(t)
			l.accept(snap(1, route()))
			l.run()
			l.policy(func(p *plan.Policy) { p.Mode = "manual" })
			l.accept(snap(2))
			cf := l.targets["public"]
			before := cf.writes
			cf.pending = delayed
			step := l.step("public", "CNAME")
			if step.Action != "delete" {
				t.Fatal(step)
			}
			if _, err := l.engine.Run(l.ctx, controller.Confirmation(step)); err != nil {
				t.Fatal(err)
			}
			if delayed {
				if s := l.step("public", "CNAME"); s.Action != "verify" {
					t.Fatal("removed inventory before readback", s)
				}
				l.restart()
				cf.pending = false
			}
			for _, s := range l.run().Steps {
				if s.Target == "public" {
					t.Fatal("verified deletion still needs another confirmation", s)
				}
			}
			if cf.writes != before+1 || len(l.targets["edge"].records[host]) != 1 {
				t.Fatal("cleanup issued additional writes")
			}
		})
	}
}

func TestApplyRejectsNonExecutableConfirmations(t *testing.T) {
	for _, action := range []string{"adopt", "conflict", "wait"} {
		t.Run(action, func(t *testing.T) {
			l := setup(t)
			d := route()
			l.accept(snap(1, d))
			l.run()
			edge := l.targets["edge"]
			switch action {
			case "adopt":
				edge.records[host][0].ID = "replacement"
				edge.records[host][0].Proof = ""
			case "conflict":
				l.bind("other", d.Gateway, "sea-edge")
				other := snap(1, d)
				other.Source = "other"
				l.accept(other)
			case "wait":
				edge.scope = "another-physical-device"
			}
			s := l.step("edge", "SNI")
			if s.Action != action {
				t.Fatal(s)
			}
			before := edge.writes
			api := controller.API{Engine: l.engine}
			api.SetTokens(map[string]string{"test-admin": "@admin"})
			preview := httptest.NewRequest(http.MethodGet, "/plan", nil)
			preview.Header.Set("Authorization", "Bearer test-admin")
			planResponse := httptest.NewRecorder()
			api.ServeHTTP(planResponse, preview)
			var out controller.Output
			if err := json.Unmarshal(planResponse.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if _, ok := out.Confirmations[s.Key()]; ok {
				t.Fatalf("preview offered apply for %s", action)
			}
			if action == "adopt" && out.Confirmations[s.Key()+"/adopt/"+s.MemberID] == "" {
				t.Fatal("preview lost the separate adoption confirmation")
			}
			body, err := json.Marshal(controller.Request{Confirmation: controller.Confirmation(s)})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/apply", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer test-admin")
			resp := httptest.NewRecorder()
			api.ServeHTTP(resp, req)
			if resp.Code != http.StatusConflict || edge.writes != before {
				t.Fatalf("apply %s returned %d, writes %d -> %d", action, resp.Code, before, edge.writes)
			}
		})
	}
}

func TestTransferredCleanupUsesDestinationMode(t *testing.T) {
	l := setup(t)
	d := route()
	l.accept(snap(1, d))
	l.run()
	l.cfg.Platform.Policies["private"] = plan.Policy{Mode: "manual", Targets: map[string]plan.Options{"internal": {}}}
	l.bind("other", d.Gateway, "private")
	incoming := snap(1, d)
	incoming.Source = "other"
	l.accept(incoming)
	entry := plan.Logical(plan.Claim{Source: "sea", Declaration: d})
	if err := l.engine.Transfer(l.ctx, entry, "sea", "other"); err != nil {
		t.Fatal(err)
	}
	// Even with no intervening reconcile, the new owner controls cleanup.
	l.restart()
	l.run()
	for _, step := range []plan.Step{l.step("edge", "SNI"), l.step("public", "CNAME")} {
		if step.Mode != "manual" || step.Action != "delete" || len(step.Refs) != 1 || step.Refs[0].Source != "other" || step.Refs[0].Policy != "private" {
			t.Fatal(step)
		}
	}
	incoming.Version++
	incoming.Ready = nil
	l.accept(incoming)
	l.run()
	if len(l.targets["public"].records[host]) != 1 || len(l.targets["edge"].records[host]) != 1 {
		t.Fatal("withdrawal reverted cleanup to the old mode")
	}
}

func TestCompetingOwnersRetainTargetsMissingFromBothPolicies(t *testing.T) {
	l := setup(t)
	d := route()
	l.accept(snap(1, d))
	l.run()
	l.cfg.Platform.Policies["private"] = plan.Policy{Mode: "auto", Targets: map[string]plan.Options{"internal": {}}}
	l.cfg.Platform.Bindings[0].AllowedPolicies = append(l.cfg.Platform.Bindings[0].AllowedPolicies, "private")
	l.bind("other", d.Gateway, "private")
	d.Policy = "private"
	l.accept(snap(2, d))
	other := snap(1, d)
	other.Source = "other"
	l.accept(other)
	l.run()
	for _, step := range []plan.Step{l.step("edge", "SNI"), l.step("public", "CNAME"), l.step("internal", "A")} {
		if step.Action != "conflict" {
			t.Fatal(step)
		}
	}
	other.Version++
	other.Ready = nil
	l.accept(other)
	l.run()
	if len(l.targets["edge"].records[host]) != 0 || len(l.targets["public"].records[host]) != 0 {
		t.Fatal("cleanup did not resume after conflict resolved")
	}
}

func TestFirstTransferRequiresEvidenceForOldOwner(t *testing.T) {
	for _, hasInventory := range []bool{false, true} {
		t.Run(map[bool]string{false: "unbound claimant", true: "different inventory owner"}[hasInventory], func(t *testing.T) {
			l := setup(t)
			d := route()
			entry := plan.Logical(plan.Claim{Source: "sea", Declaration: d})
			l.accept(snap(1, d))
			if hasInventory {
				l.run()
				l.bind("claimant", d.Gateway, "sea-edge")
			}
			l.bind("next", d.Gateway, "sea-edge")
			for _, src := range []string{"claimant", "next"} {
				s := snap(1, d)
				s.Source = src
				l.accept(s)
			}
			if err := l.engine.Transfer(l.ctx, entry, "claimant", "next"); err == nil {
				t.Fatal("transferred from an unproved owner")
			}
			if err := l.engine.Transfer(l.ctx, entry, "sea", "next"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestTransferredCleanupUnderLegacyInventory(t *testing.T) {
	l := setup(t)
	d := route()
	entry := plan.Logical(plan.Claim{Source: "sea", Declaration: d})
	l.accept(snap(1, d))
	l.run()
	l.cfg.Platform.Policies["private"] = plan.Policy{Mode: "manual", Targets: map[string]plan.Options{"internal": {}}}
	l.bind("other", d.Gateway, "private")
	other := snap(1, d)
	other.Source = "other"
	l.accept(other)

	// Earlier versions persisted the owner switch without rewriting the inventory.
	var state controller.State
	if err := l.db.Load("controller", &state); err != nil {
		t.Fatal(err)
	}
	state.Owners[entry], state.PreviousOwners[entry] = "other", "sea"
	if err := l.db.Save("controller", state); err != nil {
		t.Fatal(err)
	}
	l.restart()
	l.run()
	s := l.step("public", "CNAME")
	if s.Action != "delete" || s.Mode != "manual" || len(s.Refs) != 1 || s.Refs[0].Source != "other" {
		t.Fatal(s)
	}
	other.Version++
	other.Ready = nil
	l.accept(other)
	l.restart()
	l.run()
	if s := l.step("edge", "SNI"); s.Action != "delete" || s.Mode != "manual" {
		t.Fatal("recovered cleanup authority was lost at restart", s)
	}
	// If B had already exited when the old database was first opened, there
	// would be no remaining evidence for its policy. Never guess A's mode.
	state.Sources["other"] = controller.Source{Snapshot: other}
	if err := l.db.Save("controller", state); err != nil {
		t.Fatal(err)
	}
	l.restart()
	l.run()
	if s := l.step("edge", "SNI"); s.Action != "conflict" {
		t.Fatal("legacy cleanup with no authority must remain held", s)
	}
}
