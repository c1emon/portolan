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

type extraAnswers struct {
	Runtime
	host, kind string
	values     []string
}

func (s extraAnswers) Query(ctx context.Context, host, kind string) ([]string, error) {
	if s.host == host && s.kind == kind {
		return s.values, nil
	}
	return s.Runtime.Query(ctx, host, kind)
}

func TestSplitDNSDoesNotClaimForwardedAnswers(t *testing.T) {
	a, r := oxi(t)
	a.Local = r
	a.Runtime = extraAnswers{r, "blog.example", "CNAME", []string{"public.example"}}
	if _, err := a.Scope(t.Context()); err != nil {
		t.Fatal(err)
	}
	w := p.Value{Type: "A", Data: "192.0.2.8", TTL: 60}
	view, err := a.Read(t.Context(), "blog.example")
	if err != nil || view.Conflict != "" || len(view.Members) != 0 {
		t.Fatalf("upstream treated as local: %+v, %v", view, err)
	}
	if res := put(t, a, "blog.example", "inside", &w, nil); res.Status != p.Written {
		t.Fatal(res)
	}
	view, err = a.Read(t.Context(), "blog.example")
	if err != nil || view.Conflict != "" || view.Pending || len(view.Members) != 1 || view.Members[0].Value != w {
		t.Fatalf("split-horizon verification: %+v, %v", view, err)
	}
	w.Data = "192.0.2.9"
	if res := put(t, a, "blog.example", "inside", &w, nil); res.Status != p.Written {
		t.Fatal(res)
	}
	a.Local = nil
	view, err = a.Read(t.Context(), "blog.example")
	if err != nil || view.Conflict == "" || len(view.Members) != 1 {
		t.Fatalf("missing origin evidence should pause: %+v, %v", view, err)
	}
}

func TestPendingReloadDoesNotHideUnrelatedLocalAnswers(t *testing.T) {
	a, r := oxi(t)
	// B is an observable local response with no corresponding configured input.
	local := extraAnswers{r, "b.example", "A", []string{"192.0.2.20"}}
	a.Local = local
	a.Runtime = local
	w := p.Value{Type: "A", Data: "192.0.2.1", TTL: 60}
	r.failure = "temporarily unavailable"
	if res := put(t, a, "a.example", "op-a", &w, nil); res.Status != p.Written {
		t.Fatal(res)
	}
	b, err := a.Read(t.Context(), "b.example")
	if err != nil || b.Conflict == "" || !b.Pending || len(b.Members) != 0 {
		t.Fatal(b, err)
	}
	if res := put(t, a, "b.example", "op-b", &w, nil); res.Status != p.Rejected {
		t.Fatal(res)
	}
}

func TestPendingObservationMatchesLoadedBackup(t *testing.T) {
	a, r := oxi(t)
	a.Local = r
	w := p.Value{Type: "A", Data: "192.0.2.1", TTL: 60}
	put(t, a, "a.example", "op-a", &w, nil)
	w.Data = "192.0.2.2"
	r.failure = "busy"
	put(t, a, "a.example", "op-a", &w, nil)
	v, err := a.Read(t.Context(), "a.example")
	if err != nil || !v.Pending || v.Conflict != "" {
		t.Fatal(v, err)
	}
	a.Local = extraAnswers{r, a.Probe, "TXT", []string{"other-generation"}}
	if _, err = a.Read(t.Context(), "a.example"); err == nil {
		t.Fatal("different loaded generations were trusted")
	}
	a.Local = extraAnswers{r, a.IdentityName, "TXT", []string{"other-device"}}
	if _, err = a.Scope(t.Context()); err == nil {
		t.Fatal("different instances were trusted")
	}
	a.Local = r
	if err = os.WriteFile(a.File+".last-good", []byte("generation.example. 1 IN TXT \"wrong\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = a.Read(t.Context(), "a.example"); err == nil {
		t.Fatal("unverified backup was trusted")
	}
}

func TestFileClaimsIncludeBackupAndManualAliases(t *testing.T) {
	a, _ := oxi(t)
	dir := filepath.Dir(a.File)
	hand := filepath.Join(dir, "manual.zone")
	if e := os.WriteFile(hand, nil, 0644); e != nil {
		t.Fatal(e)
	}
	alias := filepath.Join(dir, "alias.zone")
	if e := os.Symlink(hand, alias); e != nil {
		t.Fatal(e)
	}
	a.ManualZones = []string{alias}
	writes, e := a.PhysicalKeys(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	file, _ := filepath.EvalSymlinks(a.File)
	manual, _ := filepath.EvalSymlinks(hand)
	if !slices.Contains(writes, "oxidns/file/"+file) || !slices.Contains(writes, "oxidns/file/"+file+".last-good") || !slices.Contains(writes, "oxidns/file/"+file+".candidate") {
		t.Fatal(writes)
	}
	reads, e := a.ReadOnlyKeys()
	if e != nil || !slices.Equal(reads, []string{"oxidns/file/" + manual}) {
		t.Fatal(reads, e)
	}
	for _, suffix := range []string{".candidate", ".last-good"} {
		if e = os.Link(hand, a.File+suffix); e != nil {
			t.Fatal(e)
		}
		if _, e = a.PhysicalKeys(t.Context()); e == nil {
			t.Fatal("reload input aliased to manual file was accepted", suffix)
		}
		if e = os.Remove(a.File + suffix); e != nil {
			t.Fatal(e)
		}
	}
}

func TestRecoverTruncatedBootFileWithLoadedIdentity(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		t.Run(fmt.Sprint("delayed-", delayed), func(t *testing.T) {
			a, r := oxi(t)
			a.Local = r
			w := p.Value{Type: "A", TTL: 60, Data: "192.0.2.9"}
			if delayed {
				r.failure = "reload receipt missing"
			}
			if res := put(t, a, "blog.example", "owned", &w, nil); res.Status != p.Written {
				t.Fatal(res)
			}
			if delayed {
				if _, err := r.Reload(t.Context()); err != nil {
					t.Fatal(err)
				}
			} else {
				main, err := os.ReadFile(a.File)
				good, gerr := os.ReadFile(a.File + ".last-good")
				if err != nil || gerr != nil || string(main) != string(good) {
					t.Fatal("confirmed boot input not saved")
				}
			}
			if err := os.WriteFile(a.File, nil, 0644); err != nil {
				t.Fatal(err)
			}
			v, err := a.Read(t.Context(), "blog.example")
			if err != nil || !v.Pending || v.Conflict != "" || len(v.Members) != 1 || v.Members[0].ID != "owned" {
				t.Fatal(v, err)
			}
			input, err := os.ReadFile(a.File)
			if err != nil || len(input) > 0 {
				t.Fatal("read changed boot file", err)
			}
			if res := put(t, a, "blog.example", "owned", &w, nil); res.Status != p.Written {
				t.Fatal(res)
			}
			v, err = a.Read(t.Context(), "blog.example")
			if err != nil || v.Pending || len(v.Members) != 1 || v.Members[0].ID != "owned" || len(r.rows) != 1 {
				t.Fatal(v, err)
			}
			if res := put(t, a, "blog.example", "owned", nil, nil); res.Status != p.Written || len(r.rows) != 0 {
				t.Fatal(res, r.rows)
			}
		})
	}
}
