package docker

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/config"
	p "github.com/c1emon/portolan/internal/publication"
)

func service(id string) Container {
	return Container{ID: id, Names: []string{"/" + id}, Labels: map[string]string{"com.docker.compose.project": "p", "com.docker.compose.service": id, "portolan.enable": "true", "portolan.hostnames": "a.test"}}
}

func testReader(t *testing.T) *Reader {
	r, e := New(config.Agent{Provider: "docker", Docker: &config.Docker{Endpoint: "tcp://proxy:2375"}})
	if e != nil {
		t.Fatal(e)
	}
	return r
}

func TestAggregation(t *testing.T) {
	r := testReader(t)
	st := State{Source: "test"}
	step := func(ready, waiting int, list ...Container) p.Snapshot {
		t.Helper()
		next, _, err := r.Advance(st, Observation{Engine: "a", Containers: list}, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		st = next
		s, _ := st.Snapshot()
		if len(s.Ready) != ready || len(s.Waiting) != waiting {
			t.Fatalf("%+v", s)
		}
		st.History = map[string]bool{}
		for _, w := range s.Waiting {
			st.History[w.Host] = true
		}
		for _, d := range s.Ready {
			st.History[d.Host] = true
		}
		return s
	}
	a, b := service("web"), service("api")
	base := step(1, 0, a)
	replica := service("web")
	replica.ID = "rebuilt"
	if !reflect.DeepEqual(base, step(1, 0, a, replica)) {
		t.Fatal("unstable")
	}
	replica.Labels["portolan.enable"] = "false"
	step(0, 1, a, replica)
	step(1, 0, a, replica, b)
	delete(a.Labels, "portolan.enable")
	step(0, 1, a, replica)
	a.Labels["portolan.enable"] = "false"
	b.Labels["portolan.enable"] = "false"
	step(0, 0, a, replica, b)
	b = service("api")
	a = service("web")
	b.Labels["portolan.backend"] = "other"
	step(0, 0, a, b)
	b.Labels["portolan.enable"] = "false"
	step(1, 0, a, b)
	b.Labels["portolan.enable"] = "true"
	step(0, 1, a, b)
	delete(b.Labels, "portolan.backend")
	step(1, 0, a, b)
	b.Labels["portolan.enable"] = "false"
	step(1, 0, a, b)
	a.Labels["portolan.enable"] = "false"
	step(0, 0, a, b)
	a, b = service("web"), service("api")
	a.Labels["portolan.id"] = "same"
	b.Labels["portolan.id"] = "same"
	step(1, 0, a)
	step(0, 1, a, b)
}

func TestGrace(t *testing.T) {
	r := testReader(t)
	r.Interval = time.Hour
	a := service("a")
	st := State{Source: "s"}
	step := func(delta time.Duration, list ...Container) {
		next, _, e := r.Advance(st, Observation{Engine: "a", Containers: list}, delta)
		if e != nil {
			t.Fatal(e)
		}
		st = next
	}
	step(0, a)
	step(time.Hour)
	for range 20 {
		step(2 * time.Hour)
	}
	if _, _, e := r.Advance(st, Observation{Engine: "wrong"}, time.Hour); e != ErrEngine {
		t.Fatal(e)
	}
	step(0)
	const id = "compose:p:a"
	if st.Services[id].Elapsed != 20*time.Hour {
		t.Fatal(st)
	}
	saved := st
	for range 3 {
		step(time.Hour)
	}
	if len(st.Services) != 1 {
		t.Fatal("early expiry")
	}
	step(time.Hour)
	if len(st.Services) != 0 {
		t.Fatal("late expiry")
	}
	st = saved
	r.Settings.Removal.Mode = "retain"
	step(48 * time.Hour)
	r.Settings.Removal.Mode = "grace"
	step(time.Hour)
	if st.Services[id].Elapsed != 0 {
		t.Fatal("retain counted")
	}
	step(time.Hour)
	delete(a.Labels, "portolan.enable")
	step(time.Hour, a)
	if st.Services[id].Elapsed != 0 || st.Services[id].Reason == "" {
		t.Fatal("missing enable")
	}
}

func TestRetainMigration(t *testing.T) {
	r := testReader(t)
	r.Settings.Removal.Mode = "retain"
	a := service("a")
	a.Labels["portolan.id"] = "old"
	b := service("a")
	b.Labels["portolan.id"] = "new"
	b.Labels["portolan.policy"] = "different"
	st, _, _ := r.Advance(State{}, Observation{Engine: "a", Containers: []Container{a}}, 0)
	st.History["a.test"] = true
	st, _, _ = r.Advance(st, Observation{Engine: "a", Containers: []Container{b}}, 48*time.Hour)
	s, issues := st.Snapshot()
	if len(s.Waiting) != 1 || len(issues) != 1 || !strings.Contains(issues[0], "id:new, id:old") {
		t.Fatal(s, issues)
	}
	a.Labels["portolan.enable"] = "false"
	st, _, _ = r.Advance(st, Observation{Engine: "a", Containers: []Container{a, b}}, 0)
	s, _ = st.Snapshot()
	if len(s.Ready) != 1 || s.Ready[0].Policy != "different" {
		t.Fatal(s)
	}
}

func TestPathSharingAndLocalFailure(t *testing.T) {
	r := testReader(t)
	r.Settings.Traefik = config.Traefik{Enabled: true, EntryPoints: []string{"public"}}
	a, b := service("ui"), service("api")
	for _, c := range []Container{a, b} {
		delete(c.Labels, "portolan.hostnames")
		c.Labels["traefik.enable"] = "true"
		c.Labels["traefik.http.routers.web.entrypoints"] = "public"
		c.Labels["traefik.http.routers.web.rule"] = `Host("a.test") && PathPrefix("/` + c.ID + `")`
	}
	st := State{Source: "one"}
	check := func(ready, waiting int, list ...Container) {
		t.Helper()
		next, _, e := r.Advance(st, Observation{Engine: "a", Containers: list}, time.Second)
		if e != nil {
			t.Fatal(e)
		}
		snap, _ := next.Snapshot()
		if len(snap.Ready) != ready || len(snap.Waiting) != waiting {
			t.Fatal("incorrect partial update")
		}
		st = next
		st.History = references(snap)
	}
	check(1, 0, a, b)
	a.Labels["traefik.http.routers.web.rule"] = "malformed"
	check(1, 0, a, b)
	delete(b.Labels, "portolan.enable")
	other := service("other")
	other.Labels["portolan.hostnames"] = "other.test"
	check(1, 1, a, b, other)
}
