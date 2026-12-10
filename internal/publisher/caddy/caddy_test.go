package caddy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	p "github.com/c1emon/portolan/internal/publisher"
)

func TestActiveListenerAndOrdering(t *testing.T) {
	host := "blog.example.com"
	catch := obj{"handle": raw([]any{map[string]any{"handler": "close"}})}
	hand := route("old.example.com", "192.0.2.1:443", "hand")
	routes := []obj{hand, catch}
	version := 1
	apply := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/config/apps/layer4/servers/edge" {
			http.NotFound(w, r)
			return
		}
		etag := fmt.Sprintf("%q", fmt.Sprint(version))
		w.Header().Set("ETag", etag)
		switch r.Method {
		case "GET":
			json.NewEncoder(w).Encode(obj{"@id": raw("device"), "listen": raw([]string{":443"}), "routes": raw(routes)})
		case "PATCH":
			if r.Header.Get("If-Match") != etag {
				w.WriteHeader(412)
				return
			}
			var server obj
			if e := json.NewDecoder(r.Body).Decode(&server); e != nil {
				t.Error(e)
			}
			if apply {
				routes = nil
				if e := json.Unmarshal(server["routes"], &routes); e != nil {
					t.Error(e)
				}
				version++
			}
		}
	}))
	defer srv.Close()
	a := Adapter{URL: srv.URL, Server: "edge", Identity: "device", Listen: ":443", Insert: 1, Client: srv.Client()}
	value := p.Value{Type: "SNI", Data: "192.0.2.2:443,[2001:db8::1]:443"}
	write := func() {
		v, e := a.Read(t.Context(), host)
		if e != nil || v.Conflict != "" {
			t.Fatal(v, e)
		}
		res := a.Write(t.Context(), p.Change{Host: host, Proof: "test", Want: &value, Before: v})
		if res.Status != p.Written {
			t.Fatal(res)
		}
	}
	write()
	v, _ := a.Read(t.Context(), host)
	if len(v.Members) != 0 {
		t.Fatal("receipt mistaken for active config")
	}
	apply = true
	write()
	v, _ = a.Read(t.Context(), host)
	if len(v.Members) != 1 || v.Members[0].Value != value || v.Members[0].Proof != "test" || !reflect.DeepEqual(routes[0], hand) || !reflect.DeepEqual(routes[2], catch) {
		t.Fatal(v, routes)
	}
	routes[0], routes[2] = routes[2], routes[0]
	v, _ = a.Read(t.Context(), host)
	if v.Conflict == "" {
		t.Fatal("terminal catch-all ignored")
	}
	a.Listen = ":8443"
	if _, e := a.Read(t.Context(), host); e == nil {
		t.Fatal("wrong listener accepted")
	}
}

func TestEquivalentSNIShadow(t *testing.T) {
	for _, pair := range [][2]string{{"BLOG.EXAMPLE.COM", "blog.example.com"}, {"bücher.example", "xn--bcher-kva.example"}} {
		t.Run(pair[1], func(t *testing.T) {
			first := route(pair[0], "192.0.2.1:443", "operator")
			active := route(pair[1], "192.0.2.99:443", "portolan-later")
			v, _ := inspect([]obj{first, active}, pair[1], "rev", 0)
			if v.Conflict == "" {
				t.Fatalf("duplicate SNI verified: %+v", v)
			}
			v, i := inspect([]obj{first}, pair[1], "rev", 0)
			if i != 0 || v.Conflict != "" || len(v.Members) != 1 || v.Members[0].ID != "operator" {
				t.Fatalf("existing SNI hidden from adoption: %+v", v)
			}
		})
	}
}
