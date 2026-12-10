package integration

import (
	"context"
	"testing"

	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
)

// Interrupt the engine at the point where the target has committed the change
// but the engine has not yet persisted a receipt. The test reopens the database
// with a fresh engine and leaves the target's records intact.
type interruptedDNS struct {
	*target
}

func (a *interruptedDNS) Write(ctx context.Context, change pub.Change) pub.Result {
	result := a.target.Write(ctx, change)
	if result.Status == pub.Written {
		panic(a)
	}
	return result
}

func TestFileTransferRecoversCommittedDNSUpdate(t *testing.T) {
	l := setup(t)
	independent(l)
	l.accept(snap(1, route()))
	l.run()
	file := p.Snapshot{Source: "file", Format: p.IndependentFormat, Version: 1, Synced: true,
		Backends: []p.Backend{{Name: "service", Object: "service", Addresses: []string{"192.0.2.21"}}},
		Ready:    []p.Declaration{{Ref: p.Ref{Object: host, Host: host}}}}
	l.accept(file)
	entry := (plan.Reference{EntranceID: "edge"}).Entrance(host)
	if err := l.engine.Transfer(l.ctx, entry, "sea", "file"); err != nil {
		t.Fatal(err)
	}
	l.run()
	dns := l.targets["internal"]
	original := dns.records[host]
	if len(original) != 1 {
		t.Fatalf("initial DNS records: %v", original)
	}
	id := original[0].ID
	crash := &interruptedDNS{dns}
	l.ad["internal"] = crash
	l.configure()
	file.Version++
	file.Backends[0].Addresses = []string{"192.0.2.22"}
	l.accept(file)
	func() {
		defer func() {
			if r := recover(); r != crash {
				t.Fatalf("expected interruption after target commit, got %v", r)
			}
		}()
		l.run()
	}()
	writes := dns.writes
	l.ad["internal"] = dns
	l.restart()
	// Both a retransmission and a fresh snapshot from the previous owner arrive.
	l.accept(file)
	l.accept(snap(2, route()))
	l.run()
	s := l.step("internal", "A")
	got := dns.records[host]
	if len(got) != 1 || got[0].Data != "192.0.2.22" || got[0].ID != id || dns.writes != writes ||
		s.Action != "none" || len(s.Refs) != 1 || s.Refs[0].Source != "file" || stateOf(t, l).Owners[entry] != "file" {
		t.Fatalf("recovery changed the committed record or owner: records=%v, writes=%d (was %d), step=%+v", got, dns.writes, writes, s)
	}
}
