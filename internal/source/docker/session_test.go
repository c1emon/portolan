package docker

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/agent"
	p "github.com/c1emon/portolan/internal/publication"
	"github.com/c1emon/portolan/internal/store"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
func reporter(t *testing.T, handler func(p.Snapshot) int) agent.Reporter {
	db, e := store.Open(filepath.Join(t.TempDir(), "db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	return agent.Reporter{DB: db, URL: "http://controller", HTTP: &http.Client{Transport: transport(func(req *http.Request) (*http.Response, error) {
		var s p.Snapshot
		if e := json.NewDecoder(req.Body).Decode(&s); e != nil || s.Ready == nil || s.Waiting == nil || s.Backends == nil || len(s.Backends) > 0 {
			t.Fatal("incomplete wire snapshot")
		}
		code := handler(s)
		if code == 0 {
			return nil, errors.New("lost receipt")
		}
		return &http.Response{StatusCode: code, Body: http.NoBody}, nil
	})}}
}

func TestSessionReplay(t *testing.T) {
	r := testReader(t)
	code := 204
	var got []p.Snapshot
	rep := reporter(t, func(s p.Snapshot) int { got = append(got, s); return code })
	session := Session{Base: State{Source: "one"}}
	a := service("a")
	now := time.Now()
	step := func(want uint64, list ...Container) {
		t.Helper()
		now = now.Add(time.Second)
		_, err := session.Commit(t.Context(), r, rep, Observation{Engine: "id", Containers: list}, now, false)
		if (err == nil) != (code == 204) || len(got) == 0 || got[len(got)-1].Version != want {
			t.Fatal(want, err, got)
		}
		base, e := Open(rep, "one")
		if e != nil || !reflect.DeepEqual(base, session.Base) {
			t.Fatal("recovery", e)
		}
		session = Session{Base: base}
	}
	code = 0
	step(1, a)
	code = 204
	step(2)
	step(2)
	if len(got[1].Waiting) != 1 || got[1].Waiting[0].Ref != got[0].Ready[0].Ref {
		t.Fatal("unstable reference")
	}
	step(3, a)
	a.ID = "rebuilt"
	step(3, a)
	if _, err := Open(rep, "other"); err == nil {
		t.Fatal("wrong source")
	}
	if _, err := session.Commit(t.Context(), r, rep, Observation{Engine: "different"}, now, false); err != ErrEngine || len(got) != 5 {
		t.Fatal("wrong engine")
	}
	r = testReader(t)
	r.Settings.Endpoint = "tcp://replacement:2375"
	step(3, a)
	a.Labels["portolan.enable"] = "false"
	code = 0
	step(4, a)
	code = 204
	step(4, a)
	if len(got[6].Ready)+len(got[6].Waiting) != 0 || !reflect.DeepEqual(got[6], got[7]) {
		t.Fatal("withdrawal not replayed")
	}
	if e := rep.DB.Save("providerState", map[string]int{"Format": 1}); e != nil {
		t.Fatal(e)
	}
	if _, e := Open(rep, "one"); e != ErrState {
		t.Fatal("corrupt checkpoint accepted")
	}
}

func TestCandidateDecision(t *testing.T) {
	for _, code := range []int{403, 0, 204} {
		r := testReader(t)
		s := Session{Base: State{Source: "one"}}
		var rep agent.Reporter
		var reserved checkpoint
		rep = reporter(t, func(snap p.Snapshot) int {
			if snap.Version == 1 {
				return 204
			}
			if snap.Version == 2 {
				if err := rep.DB.Load("providerState", &reserved); err != nil || reserved.Pending == nil {
					t.Fatal("missing atomic reservation")
				}
				recovered, e := Open(rep, "one")
				if e != nil || !reflect.DeepEqual(recovered, *reserved.Pending) {
					t.Fatal("crash recovery", e)
				}
				return code
			}
			return 204
		})
		a := service("a")
		o := Observation{Engine: "id", Containers: []Container{a}}
		if _, e := s.Commit(t.Context(), r, rep, o, time.Now(), false); e != nil {
			t.Fatal(e)
		}
		old := s.Base
		a.Labels["portolan.hostnames"] = "b.test"
		_, err := s.Commit(t.Context(), r, rep, o, time.Now(), true)
		if errors.Is(err, agent.ErrNotAccepted) != (code == 403) {
			t.Fatal(err)
		}
		recovered, e := Open(rep, "one")
		if e != nil || !reflect.DeepEqual(s.Base, recovered) || reflect.DeepEqual(old, s.Base) != (code == 403) {
			t.Fatal(code, e)
		}
		a.Labels["portolan.hostnames"] = "c.test"
		if _, e := s.Commit(t.Context(), r, rep, o, time.Now(), false); e != nil {
			t.Fatal(e)
		}
		st, _ := rep.State("one")
		if st.Confirmed != 3 {
			t.Fatal("version reused")
		}
	}
}

func TestWriteFailure(t *testing.T) {
	for _, before := range []bool{true, false} {
		var rep agent.Reporter
		rep = reporter(t, func(s p.Snapshot) int {
			if before {
				t.Fatal("sent before commit")
			}
			rep.DB.Close()
			return 204
		})
		if before {
			rep.DB.Close()
		}
		session := Session{Base: State{Source: "one"}}
		if _, e := session.Commit(t.Context(), testReader(t), rep, Observation{Engine: "a"}, time.Now(), false); e != ErrState {
			t.Fatal(e)
		}
	}
}

func TestProxyIdentityRecovery(t *testing.T) {
	r := testReader(t)
	rep := reporter(t, func(p.Snapshot) int { return 204 })
	session := Session{Base: State{Source: "one"}}
	for i, id := range []string{"first", "wrong", "first"} {
		proxy := mock(t, func(w http.ResponseWriter, q *http.Request) {
			if q.URL.Path == "/v1.44/info" {
				json.NewEncoder(w).Encode(map[string]string{"ID": id})
				return
			}
			if i == 0 {
				json.NewEncoder(w).Encode([]Container{service("a")})
			} else {
				w.Write([]byte("[]"))
			}
		})
		_, e := session.Commit(t.Context(), r, rep, proxy.Scan(t.Context()), time.Now(), false)
		if (e == ErrEngine) != (i == 1) {
			t.Fatal(i, e)
		}
		base, e := Open(rep, "one")
		if e != nil || base.Engine != "first" || len(base.Services) != 1 {
			t.Fatal(i, e)
		}
		session = Session{Base: base}
	}
}

func TestGraceAcrossOutageAndRestart(t *testing.T) {
	r := testReader(t)
	r.Interval = time.Hour
	var last p.Snapshot
	rep := reporter(t, func(s p.Snapshot) int { last = s; return 204 })
	session := Session{Base: State{Source: "one"}}
	now := time.Now()
	scan := func(list ...Container) {
		t.Helper()
		now = now.Add(time.Hour)
		if _, e := session.Commit(t.Context(), r, rep, Observation{Engine: "a", Containers: list}, now, false); e != nil {
			t.Fatal(e)
		}
	}
	scan(service("a"))
	scan()
	for range 20 {
		scan()
	}
	if _, e := session.Commit(t.Context(), r, rep, Observation{Err: errRead}, now, false); e != errRead {
		t.Fatal(e)
	}
	now = now.Add(8 * time.Hour)
	base, err := Open(rep, "one")
	if err != nil {
		t.Fatal(err)
	}
	session = Session{Base: base}
	scan()
	if session.Base.Services["compose:p:a"].Elapsed != 20*time.Hour {
		t.Fatal("counted outage")
	}
	for range 3 {
		scan()
	}
	if last.Version != 2 || len(last.Waiting) != 1 {
		t.Fatal("early withdrawal")
	}
	scan()
	if last.Version != 3 || len(last.Waiting) != 0 || len(last.Ready) != 0 {
		t.Fatal("withdrawal missing")
	}
	var c checkpoint
	if e := rep.DB.Load("providerState", &c); e != nil {
		t.Fatal(e)
	}
	c.Active.History["a.test"] = true // crash after durable 204, before pruning
	if e := rep.DB.Save("providerState", c); e != nil {
		t.Fatal(e)
	}
	base, err = Open(rep, "one")
	if err != nil || len(base.History) != 0 {
		t.Fatal("stale waiting reference")
	}
}

func TestRejectedBaselineIntegrity(t *testing.T) {
	for _, candidate := range []bool{true, false} {
		r := testReader(t)
		code := 204
		rep := reporter(t, func(p.Snapshot) int { return code })
		s := Session{Base: State{Source: "one"}}
		a := service("a")
		o := Observation{Engine: "id", Containers: []Container{a}}
		if _, e := s.Commit(t.Context(), r, rep, o, time.Now(), false); e != nil {
			t.Fatal(e)
		}
		code = 403
		a.Labels["portolan.hostnames"] = "b.test"
		if _, e := s.Commit(t.Context(), r, rep, o, time.Now(), candidate); !errors.Is(e, agent.ErrNotAccepted) {
			t.Fatal(e)
		}
		b, e := Open(rep, "one")
		if e != nil || !reflect.DeepEqual(b, s.Base) {
			t.Fatal("valid rejection", e)
		}
		var c checkpoint
		if e := rep.DB.Load("providerState", &c); e != nil {
			t.Fatal(e)
		}
		history := c.Active.History
		c.Active.History = map[string]bool{}
		if e := rep.DB.Save("providerState", c); e != nil {
			t.Fatal(e)
		}
		if _, e := Open(rep, "one"); e != ErrState {
			t.Fatal("lost reference history after rejection")
		}
		c.Active.History = history
		c.Active.Services = map[string]Service{}
		if e := rep.DB.Save("providerState", c); e != nil {
			t.Fatal(e)
		}
		if _, e := Open(rep, "one"); e != ErrState {
			t.Fatal("lost active services after rejection")
		}
	}
}
