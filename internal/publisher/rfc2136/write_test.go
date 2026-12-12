package rfc2136

import (
	"slices"
	"sync"
	"testing"
	"time"

	p "github.com/c1emon/portolan/internal/publisher"
	"github.com/miekg/dns"
)

// zoneState is a small, signed test authority. Evaluate prerequisites against
// server state independently of what was visible to the preceding queries.
type zoneState struct {
	sync.Mutex
	records []dns.RR
	race    dns.RR
	mode    string
	updates int
}

func sameRecord(a, b dns.RR) bool {
	copy := dns.Copy(a)
	copy.Header().Class = dns.ClassINET
	return dns.IsDuplicate(copy, b)
}

func satisfied(requirements, records []dns.RR) bool {
	for _, cond := range requirements {
		h := cond.Header()
		found := false
		for _, rr := range records {
			if h.Name != rr.Header().Name || h.Rrtype != dns.TypeANY && h.Rrtype != rr.Header().Rrtype {
				continue
			}
			if h.Class == dns.ClassNONE || !slices.ContainsFunc(requirements, func(r dns.RR) bool { return dns.IsDuplicate(rr, r) }) {
				return false
			}
			found = found || dns.IsDuplicate(cond, rr)
		}
		if h.Class == dns.ClassINET && !found {
			return false
		}
	}
	return true
}

func (z *zoneState) serve(t *testing.T) *Adapter {
	a := testServer(t, func(q, r *dns.Msg) {
		z.Lock()
		defer z.Unlock()
		if q.Opcode != dns.OpcodeUpdate {
			if z.mode == "read failure" && z.updates > 0 {
				r.Rcode = dns.RcodeServerFailure
				return
			}
			if z.mode == "owner disappeared" && z.updates > 0 && q.Question[0].Qtype == dns.TypeCNAME {
				// The direct CNAME lookup sees NXDOMAIN after the address
				// queries succeeded. Only the separate TXT marker survives.
				z.records = slices.DeleteFunc(z.records, func(rr dns.RR) bool { return rr.Header().Name == host })
			}
			authority(t, q, r, z.records)
			return
		}
		z.updates++
		if z.race != nil {
			z.records = append(z.records, z.race)
		}
		id := parseRR(t, `_portolan-id.example.org. 60 IN TXT "test"`)
		if z.mode == "identity changed" {
			id.(*dns.TXT).Txt = []string{"changed"}
		}
		if !satisfied(q.Answer, append(slices.Clone(z.records), id)) {
			r.Rcode = dns.RcodeNXRrset
			return
		}
		switch z.mode {
		case "omit zone":
			r.Question = nil
		case "omit zone refused":
			r.Question = nil
			r.Rcode = dns.RcodeRefused
			return
		case "omit zone with prerequisites":
			r.Question = nil
			r.Answer = q.Answer
			return
		case "wrong zone":
			r.Question[0].Name = "other.example.org."
			return
		case "deny TXT":
			for _, rr := range q.Ns {
				if rr.Header().Rrtype == dns.TypeTXT {
					r.Rcode = dns.RcodeRefused
					return
				}
			}
		case "unsigned":
			r.Extra = nil
		case "bad MAC":
			r.IsTsig().OtherData = "bad"
		case "lost":
			r.Response = false
		case "ignored":
			return
		case "server failure":
			r.Rcode = dns.RcodeServerFailure
			return
		}
		for _, rr := range q.Ns {
			if rr.Header().Class == dns.ClassNONE {
				if z.mode == "residual" && rr.Header().Rrtype == dns.TypeTXT {
					continue
				}
				z.records = slices.DeleteFunc(z.records, func(x dns.RR) bool { return sameRecord(rr, x) })
			} else if rr.Header().Class == dns.ClassINET {
				z.records = append(z.records, rr)
			} else {
				t.Error("unexpected broad delete")
			}
		}
	})
	if z.mode == "lost" {
		a.client.Timeout = 100 * time.Millisecond
	}
	return a
}

func readView(t *testing.T, a *Adapter) p.View {
	t.Helper()
	v, err := a.Read(t.Context(), host)
	if err != nil || v.Conflict != "" {
		t.Fatalf("read %+v: %v", v, err)
	}
	return v
}

func TestExactUpdatesAndAdoption(t *testing.T) {
	z := &zoneState{records: []dns.RR{businessRR(host, second.Value)}}
	a := z.serve(t)
	c := p.Change{Host: host, Proof: first.Proof, Want: &first.Value, Before: readView(t, a)}
	if got := a.Write(t.Context(), c); got.Status != p.Verified {
		t.Fatal(got)
	}
	c.ID = first.ID
	c.Before = readView(t, a)
	c.Want = &second.Value
	if got := a.Write(t.Context(), c); got.Status != p.Conflict {
		t.Fatal(got)
	}
	next := first.Value
	next.TTL = 120
	c.Want = &next
	if got := a.Write(t.Context(), c); got.Status != p.Conflict {
		t.Fatal(got)
	}
	next = first.Value
	next.Data = "192.0.2.9"
	if got := a.Write(t.Context(), c); got.Status != p.Verified {
		t.Fatal(got)
	}
	c.Before = readView(t, a)
	c.Want = nil
	if got := a.Write(t.Context(), c); got.Status != p.Verified {
		t.Fatal(got)
	}
	v := readView(t, a)
	if len(v.Members) != 1 || v.Members[0].Proof != "" || v.Members[0].Value != second.Value {
		t.Fatal(v)
	}
	adopt := p.Change{Host: host, Before: v, ID: v.Members[0].ID, Proof: second.Proof, Want: &second.Value}
	if got := a.Adopt(t.Context(), adopt); got.Status != p.Verified || got.ID != second.ID {
		t.Fatal(got)
	}
	if got := a.Adopt(t.Context(), adopt); got.Status != p.Conflict {
		t.Fatal(got)
	}
	if got := readView(t, a); !slices.Equal(got.Members, []p.Member{second}) {
		t.Fatal(got)
	}
}

func TestSharedTTL(t *testing.T) {
	z := &zoneState{records: []dns.RR{businessRR(host, first.Value), businessRR(host, second.Value), markerRR(mark, first), markerRR(mark, second)}}
	a := z.serve(t)
	x, y := first.Value, second.Value
	x.TTL, y.TTL = 120, 120
	c := p.Change{Host: host, ID: first.ID, Proof: first.Proof, Before: readView(t, a), Want: &x}
	if got := a.Write(t.Context(), c); got.Status != p.Conflict {
		t.Fatal(got)
	}
	c.Approved = map[string]*p.Value{first.ID: &x, second.ID: &y}
	if got := a.Write(t.Context(), c); got.Status != p.Verified {
		t.Fatal(got)
	}
	v := readView(t, a)
	if len(v.Members) != 2 || v.Members[0].Value != x || v.Members[1].Value != y {
		t.Fatal(v)
	}
	z.Lock()
	defer z.Unlock()
	if z.updates != 1 {
		t.Fatalf("updates %d", z.updates)
	}
}

func TestConcurrentConflicts(t *testing.T) {
	for _, race := range []string{
		mark + " 60 IN CNAME other.example.org.",
		host + " 60 IN NS ns.example.org.",
		"eu.example.org. 60 IN NS ns.example.org.",
		mark + " 60 IN NS ns.example.org.",
		"eu._portolan.example.org. 60 IN NS ns.example.org.",
		"_portolan.example.org. 60 IN NS ns.example.org.",
		host + " 60 IN CNAME other.example.org.",
		host + " 60 IN A 192.0.2.2",
		host + " 60 IN MX 1 mx.example.org.",
	} {
		t.Run(race, func(t *testing.T) {
			z := &zoneState{race: parseRR(t, race)}
			want := first.Value
			if z.race.Header().Rrtype == dns.TypeMX {
				want = p.Value{Type: "CNAME", Data: "other.example.org", TTL: 60}
			}
			a := z.serve(t)
			got := a.Write(t.Context(), p.Change{Host: host, Proof: first.Proof, Want: &want})
			if got.Status != p.Conflict {
				t.Fatal(got)
			}
			z.Lock()
			defer z.Unlock()
			if z.updates != 1 || len(z.records) != 1 || z.records[0] != z.race {
				t.Fatal("partial mutation or missing conditional update")
			}
		})
	}
}

func TestReceipts(t *testing.T) {
	for mode, status := range map[string]p.Outcome{
		"omit zone refused": p.Rejected, "omit zone with prerequisites": p.Unknown, "wrong zone": p.Unknown,
		"ignored": p.Written, "lost": p.Unknown, "unsigned": p.Unknown, "bad MAC": p.Unknown,
		"server failure": p.Unknown, "read failure": p.Written, "residual": p.Written, "deny TXT": p.Rejected, "identity changed": p.Conflict,
	} {
		t.Run(mode, func(t *testing.T) {
			z := &zoneState{mode: mode}
			c := p.Change{Host: host, Proof: first.Proof, Want: &first.Value}
			if mode == "residual" {
				z.records = []dns.RR{businessRR(host, first.Value), markerRR(mark, first)}
				c.ID = first.ID
				c.Want = nil
				c.Before = p.View{Members: []p.Member{first}}
			}
			a := z.serve(t)
			got := a.Write(t.Context(), c)
			if got.Status != status || got.Reason == "" {
				t.Fatal(got)
			}
			z.Lock()
			defer z.Unlock()
			if z.updates != 1 {
				t.Fatalf("updates %d", z.updates)
			}
			if (status == p.Rejected || status == p.Conflict) && len(z.records) != 0 {
				t.Fatal("unexpected mutation")
			}
		})
	}
}

func TestUpdateWithoutEchoedZone(t *testing.T) {
	a := (&zoneState{mode: "omit zone"}).serve(t)
	got := a.Write(t.Context(), p.Change{Host: host, Proof: first.Proof, Want: &first.Value})
	if got.Status != p.Verified || !slices.Equal(readView(t, a).Members, []p.Member{first}) {
		t.Fatal(got)
	}
}

func TestOwnerDisappearsDuringReadback(t *testing.T) {
	for _, want := range []p.Value{
		first.Value,
		{Type: "AAAA", Data: "2001:db8::1", TTL: 60},
		{Type: "CNAME", Data: "other.example.org", TTL: 60},
	} {
		t.Run(want.Type, func(t *testing.T) {
			a := (&zoneState{mode: "owner disappeared"}).serve(t)
			got := a.Write(t.Context(), p.Change{Host: host, Proof: "proof", Want: &want})
			if got.Status != p.Written || got.Reason == "" {
				t.Fatalf("inconsistent signed observation must remain unverified: %+v", got)
			}
		})
	}
}

func TestChangedExistingRRSetsRejectEntireWithdrawal(t *testing.T) {
	for _, race := range []dns.RR{
		businessRR(host, p.Value{Type: "A", Data: "192.0.2.3", TTL: 60}),
		markerRR(mark, p.Member{Proof: "unexpected", Value: second.Value}),
	} {
		z := &zoneState{records: []dns.RR{businessRR(host, first.Value), businessRR(host, second.Value), markerRR(mark, first)}, race: race}
		a := z.serve(t)
		c := p.Change{Host: host, ID: first.ID, Proof: first.Proof, Before: readView(t, a)}
		if got := a.Write(t.Context(), c); got.Status != p.Conflict {
			t.Fatal(got)
		}
		z.Lock()
		intact := z.updates == 1 && len(z.records) == 4
		z.Unlock()
		if !intact {
			t.Fatal("withdrawal was not conditionally rejected")
		}
	}
}

func TestAliasRequiresVacantName(t *testing.T) {
	want := p.Value{Type: "CNAME", Data: "other.example.org", TTL: 60}
	c := p.Change{Host: host, Proof: "alias", Want: &want}
	z := &zoneState{records: []dns.RR{parseRR(t, host+" 60 IN TXT \"hidden\"")}}
	if got := z.serve(t).Write(t.Context(), c); got.Status != p.Conflict {
		t.Fatal(got)
	}
	a := new(zoneState).serve(t)
	if got := a.Write(t.Context(), c); got.Status != p.Verified {
		t.Fatal(got)
	}
	c.ID = c.Proof
	c.Before = readView(t, a)
	want.Data = "changed.example.org"
	if got := a.Write(t.Context(), c); got.Status != p.Verified {
		t.Fatal(got)
	}
	c.Before = readView(t, a)
	c.Want = nil
	if got := a.Write(t.Context(), c); got.Status != p.Verified {
		t.Fatal(got)
	}
}
