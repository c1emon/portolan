package oxidns

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	p "github.com/c1emon/portolan/internal/publisher"
)

type resolver struct {
	path, probe, gen string
	rows             []row
	failure          string
	reloads          int
}

func (r *resolver) Query(_ context.Context, h, t string) ([]string, error) {
	if h == r.probe && t == "TXT" && r.gen != "" {
		return []string{r.gen}, nil
	}
	if h == "identity.example" && t == "TXT" {
		return []string{"origin"}, nil
	}
	var vs []string
	for _, row := range r.rows {
		if row.host == h && row.m.Type == t {
			vs = append(vs, row.m.Data)
		}
	}
	slices.Sort(vs)
	return vs, nil
}
func (r *resolver) Reload(context.Context) (bool, error) {
	r.reloads++
	fail := r.failure
	r.failure = ""
	if fail != "" {
		return fail == "invalid", errors.New(fail)
	}
	data, e := os.ReadFile(r.path)
	if e != nil {
		return false, e
	}
	r.rows, r.gen, e = parse(data, false, r.probe)
	return e != nil, e
}
func oxi(t *testing.T) (*Adapter, *resolver) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "managed.zone")
	if e := os.WriteFile(path, nil, 0644); e != nil {
		t.Fatal(e)
	}
	r := &resolver{path: path, probe: "generation.example"}
	a := &Adapter{File: path, Probe: r.probe, Identity: "origin", IdentityName: "identity.example", Runtime: r}
	return a, r
}
func put(t *testing.T, a *Adapter, h, id string, w *p.Value, allowed map[string]*p.Value) p.Result {
	t.Helper()
	v, e := a.Read(t.Context(), h)
	if e != nil {
		t.Fatal(e)
	}
	c := p.Change{Host: h, Proof: id, Before: v, Want: w, Approved: allowed}
	for _, m := range v.Members {
		if m.ID == id {
			c.ID = id
		}
	}
	return a.Write(t.Context(), c)
}
func TestSharedReloadAndRollback(t *testing.T) {
	for _, keep := range []bool{true, false} {
		t.Run(fmt.Sprint("pending-authorized-", keep), func(t *testing.T) {
			a, r := oxi(t)
			hand := filepath.Join(filepath.Dir(a.File), "hand.zone")
			manual := "manual.example. 60 IN A 192.0.2.44\nalias.example. 60 IN CNAME manual.example.\n"
			if e := os.WriteFile(hand, []byte(manual), 0644); e != nil {
				t.Fatal(e)
			}
			a.ManualZones = []string{hand}
			va := p.Value{Type: "A", Data: "192.0.2.1", TTL: 60}
			vb := p.Value{Type: "AAAA", Data: "2001:db8::1", TTL: 60}
			r.failure = "temporarily busy"
			if res := put(t, a, "a.example", "op-a", &va, nil); res.Status != p.Written {
				t.Fatal(res)
			}
			vaView, _ := a.Read(t.Context(), "a.example")
			if !vaView.Pending {
				t.Fatal("unloaded file treated as live")
			}
			allowed := map[string]*p.Value{}
			if keep {
				allowed["op-a"] = &va
			}
			if res := put(t, a, "b.example", "op-b", &vb, allowed); res.Status != p.Written {
				t.Fatal(res)
			}
			av, _ := a.Read(t.Context(), "a.example")
			bv, _ := a.Read(t.Context(), "b.example")
			if av.Pending || bv.Pending || len(bv.Members) != 1 || keep != (len(av.Members) == 1) {
				t.Fatal(av, bv)
			}
			if !keep {
				put(t, a, "a.example", "op-a", &va, nil)
			}
			before, _ := os.ReadFile(a.File)
			invalid := va
			invalid.Data = "invalid-address"
			if res := put(t, a, "a.example", "op-a", &invalid, nil); res.Status != p.Rejected {
				t.Fatal(res)
			}
			after, _ := os.ReadFile(a.File)
			if string(after) != string(before) {
				t.Fatal("invalid candidate installed")
			}
			r.failure = "invalid"
			next := va
			next.Data = "192.0.2.3"
			if res := put(t, a, "a.example", "op-a", &next, nil); res.Status != p.Rejected {
				t.Fatal(res)
			}
			if _, e := r.Reload(t.Context()); e != nil {
				t.Fatal(e)
			}
			av, _ = a.Read(t.Context(), "a.example")
			bv, _ = a.Read(t.Context(), "b.example")
			if av.Pending || av.Members[0].Value != va || bv.Members[0].Value != vb {
				t.Fatal("rollback lost boot input or another update")
			}
			if res := put(t, a, "a.example", "op-a", nil, nil); res.Status != p.Written {
				t.Fatal(res)
			}
			alias := p.Value{Type: "CNAME", Data: "edge.example", TTL: 60}
			put(t, a, "a.example", "op-c", &alias, nil)
			av, _ = a.Read(t.Context(), "a.example")
			if av.Pending || len(av.Members) != 1 || av.Members[0].Value != alias {
				t.Fatal(av)
			}
			unchanged, _ := os.ReadFile(hand)
			if string(unchanged) != manual {
				t.Fatal("manual file modified")
			}
			for _, h := range []string{"manual.example", "alias.example"} {
				v, e := a.Read(t.Context(), h)
				if e != nil || len(v.Members) != 1 || !v.Members[0].ManualOnly {
					t.Fatal(v, e)
				}
			}
		})
	}
}
func TestLiveReloadReadsCompletion(t *testing.T) {
	done := false
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			done = true
			w.WriteHeader(202)
			return
		}
		if done {
			fmt.Fprint(w, `{"status":"failed","last_completed_ms":2,"last_error":"failed to parse arbitrary file 'managed.zone'"}`)
		} else {
			fmt.Fprint(w, `{"status":"ok","last_completed_ms":1}`)
		}
	}))
	defer s.Close()
	invalid, e := (Live{URL: s.URL + "/api/reload", Client: s.Client()}).Reload(t.Context())
	if !invalid || e == nil {
		t.Fatal("accepted request mistaken for successful reload")
	}
}

func TestManualSelectorsBlockCompletedMigration(t *testing.T) {
	a, _ := oxi(t)
	w := p.Value{Type: "A", TTL: 60, Data: "192.0.2.4"}
	put(t, a, "blog.example", "id", &w, nil)
	hosts := filepath.Join(filepath.Dir(a.File), "hosts.txt")
	if e := os.WriteFile(hosts, []byte("domain:EXAMPLE. 192.0.2.4\n"), 0644); e != nil {
		t.Fatal(e)
	}
	a.ManualHosts = []string{hosts}
	v, e := a.Read(t.Context(), "blog.example")
	if e != nil || v.Conflict == "" {
		t.Fatal(v, e)
	}
}
