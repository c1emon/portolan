package integration

import (
	"slices"
	"testing"

	"github.com/c1emon/portolan/internal/controller"
	pub "github.com/c1emon/portolan/internal/publisher"
)

func TestMarkerRecoveryChecksRetainedMembers(t *testing.T) {
	for _, scenario := range []string{"missing manual", "missing managed", "missing marker", "concurrent addition and TTL change"} {
		t.Run(scenario, func(t *testing.T) {
			l, a := markerLab(t)
			d := route()
			d.Addresses = []string{"192.0.2.1", "192.0.2.2"}
			a.records[host] = []pub.Member{manualA("192.0.2.3")}
			l.accept(snap(1, d))
			l.run()
			d.Addresses = d.Addresses[1:]
			l.accept(snap(2, d))
			interrupt(t, l, a, func() { l.run() })
			retained := slices.Clone(a.records[host])
			if len(retained) != 2 || retained[0].Proof != "" || retained[1].Proof == "" {
				t.Fatal("unexpected post-delete members", retained)
			}
			switch scenario {
			case "missing manual":
				a.records[host] = retained[1:]
			case "missing managed":
				a.records[host] = retained[:1]
			case "missing marker":
				a.records[host][1] = manualA(retained[1].Data)
			case "concurrent addition and TTL change":
				a.records[host] = append(a.records[host], manualA("192.0.2.4"))
				for n := range a.records[host] {
					a.records[host][n].TTL = 120
				}
				// Recovery should settle the delete. A separate mixed-ownership
				// TTL discrepancy remains on the one desired address.
				r := l.run()
				count := 0
				for _, s := range r.Steps {
					if s.Target == "internal" {
						count++
						if s.Want == nil || s.PendingWrite != nil || s.Action != "conflict" {
							t.Fatal(s)
						}
					}
				}
				if count != 1 || a.writes != 3 {
					t.Fatal("unrelated changes blocked recovery", count, a.writes)
				}
				return
			}
			l.run()
			l.restart()
			s := l.step("internal", "A")
			if s.Action != "conflict" || s.PendingWrite == nil || a.writes != 3 {
				t.Fatal("lost evidence or retried while retained member changed", s, a.writes)
			}
			a.records[host] = retained
			l.run()
			if s := l.step("internal", "A"); s.Action != "none" || a.writes != 3 {
				t.Fatal("could not recover after restoring retained members", s)
			}
		})
	}
}

func TestMarkerCrossFamilyAdoption(t *testing.T) {
	v4 := manualA("192.0.2.1")
	v6 := pub.Member{ID: "manual:AAAA:2001:db8::2", Value: pub.Value{Type: "AAAA", Data: "2001:db8::2", TTL: 60}}
	for _, manual := range []pub.Member{v4, v6} {
		t.Run(manual.Type, func(t *testing.T) {
			original := v4
			if manual.Type == "A" {
				original = v6
			}
			l, a := markerLab(t)
			d := route()
			d.Addresses = []string{original.Data}
			a.records[host] = []pub.Member{manual}
			l.accept(snap(1, d))
			l.run()
			before := slices.Clone(a.records[host])
			d.Addresses = []string{manual.Data}
			l.accept(snap(2, d))
			l.run()
			if !slices.Equal(before, a.records[host]) || a.writes != 1 {
				t.Fatal("removed prior address before adoption", a.records[host])
			}
			s := l.step("internal", manual.Type)
			if err := l.engine.Adopt(l.ctx, controller.Confirmation(s)); err != nil {
				t.Fatal(err)
			}
			l.run()
			if len(a.records[host]) != 1 || a.records[host][0].Value != manual.Value || a.records[host][0].Proof == "" || a.writes != 3 {
				t.Fatal("failed to replace address after adoption", a.records[host])
			}
		})
	}
}
