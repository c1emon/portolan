package docker

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/c1emon/portolan/internal/config"
)

func TestLabels(t *testing.T) {
	l := map[string]string{"portolan.enable": "true", "portolan.hostnames": "A.test, a.test , b.test", "portolan.backend": "one"}
	c := Container{Names: []string{"/abc"}, Labels: l}
	check := func(want string) {
		id, _, e := identity(c)
		if id != want || (e != nil) != (want == "") {
			t.Fatal(want, id)
		}
	}
	check("name:abc")
	l["com.docker.compose.project"] = "a"
	check("")
	l["com.docker.compose.service"] = "b"
	check("compose:a:b")
	l["portolan.id"] = "a"
	check("id:a")
	l["portolan.id"] = ""
	check("")
	d, reason := declaration(l, config.Traefik{})
	if reason != "" || d.Backend != "one" || !slices.Equal(d.Hosts, []string{"a.test", "b.test"}) {
		t.Fatal(reason)
	}
	for k, v := range map[string]string{"routers": "r", "enable": "1", "hostnames": "a.test,", "policy": "", "backend": "http://a"} {
		copy := maps.Clone(l)
		copy["portolan."+k] = v
		if _, reason := declaration(copy, config.Traefik{}); reason == "" {
			t.Fatal(k)
		}
	}
}

func TestRouters(t *testing.T) {
	const base = "traefik.http.routers."
	l := map[string]string{"portolan.enable": "true", "traefik.enable": "true", base + "A.entryPoints": "private,public", base + "a.rule": `Host("a.test")`, base + "b.entrypoints": "private", base + "b.rule": `Host("b.test")`}
	tr := config.Traefik{Enabled: true, EntryPoints: []string{"public"}}
	check := func(want string) {
		t.Helper()
		c, r := declaration(l, tr)
		if strings.Join(c.Hosts, ",") != want || (r == "") != (want != "") {
			t.Fatal(want, r)
		}
	}
	check("a.test")
	tr.RequireTLS = true
	check("")
	l[base+"a.tls"] = "true"
	check("a.test")
	for _, v := range []string{"", "b", "a,missing", "a,"} {
		l["portolan.routers"] = v
		check("")
	}
	l["portolan.routers"] = "A"
	check("a.test")
	l[base+"a.Rule"] = "duplicate"
	check("")
}

func TestRules(t *testing.T) {
	a, b, path := `Host("a.test")`, "Host(\u0060B.test\u0060)", `PathPrefix("/api")`
	for rule, want := range map[string]string{"(" + a + " || " + b + ") && " + path: "a.test,b.test", a + "||" + b + "&&" + a: "a.test", "(" + a + "||" + b + ")&&" + b: "b.test", path + "&&" + b: "b.test"} {
		h, ok := parseRule(rule)
		if !ok || strings.Join(slices.Sorted(maps.Keys(h)), ",") != want {
			t.Fatal(rule)
		}
	}
	for _, rule := range []string{a + "||" + path, a + "&&" + b, "!" + a, a + " trailing", a + "| |" + b, "(" + a, `HostRegexp("a")`, `Host("*.test")`, a + `&&Unknown("/")`, strings.Repeat("(", 34) + a + strings.Repeat(")", 34), strings.Repeat(" ", 8192) + a} {
		if _, ok := parseRule(rule); ok {
			t.Fatal("invalid rule accepted")
		}
	}
}

func TestNonASCIIHost(t *testing.T) {
	for _, v := range []string{"İ.example.com", "K.example.com"} {
		if _, reason := declaration(map[string]string{"portolan.enable": "true", "portolan.hostnames": "good.test," + v}, config.Traefik{}); reason == "" {
			t.Error("accepted non-ASCII hostname")
		}
		if _, ok := parseRule(`Host("` + v + `")`); ok {
			t.Error("accepted non-ASCII Host")
		}
	}
}
