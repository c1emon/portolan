package cloudflare

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	cf "github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/option"

	p "github.com/c1emon/portolan/internal/publisher"
)

func TestRecordIDs(t *testing.T) {
	host := "blog.example.com"
	records := map[string]record{"manual": {ID: "manual", Name: host, Type: "A", TTL: 60, Content: "192.0.2.1"}}
	seq := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer testing" {
			t.Error("missing SDK auth")
		}
		if r.URL.Path == "/zones/zone" {
			fmt.Fprint(w, `{"success":true,"result":{"id":"zone","name":"example.com","account":{"id":"account"}}}`)
			return
		}
		id := strings.TrimPrefix(r.URL.Path, "/zones/zone/dns_records")
		id = strings.TrimPrefix(id, "/")
		switch r.Method {
		case "GET":
			if r.URL.Query().Get("name") != host {
				t.Error("unscoped list")
			}
			var list []record
			for _, rr := range records {
				list = append(list, rr)
			}
			json.NewEncoder(w).Encode(map[string]any{"success": true, "result": list, "result_info": map[string]int{"total_pages": 1}})
			return
		case "POST", "PATCH":
			var b record
			if e := json.NewDecoder(r.Body).Decode(&b); e != nil {
				t.Error(e)
			}
			if id == "" {
				seq++
				id = strconv.Itoa(seq)
			} else {
				b.Comment = records[id].Comment
			}
			b.ID = id
			records[id] = b
		case "DELETE":
			delete(records, id)
		}
		json.NewEncoder(w).Encode(map[string]any{"success": true, "result": map[string]string{"id": id}})
	}))
	defer srv.Close()
	a := &Adapter{[32]byte{}, cf.NewClient(option.WithBaseURL(srv.URL), option.WithAPIToken("testing"), option.WithMaxRetries(0)), "zone", "example.com"}
	if s, e := a.Scope(t.Context()); e != nil || s != "cloudflare/account/zone" {
		t.Fatal(s, e)
	}
	for _, w := range []p.Value{{Type: "A", Data: "192.0.2.2", TTL: 60}, {Type: "AAAA", Data: "2001:db8::1", TTL: 60}, {Type: "CNAME", Data: "edge.example.net", TTL: 1}} {
		v, e := a.Read(t.Context(), host)
		if e != nil {
			t.Fatal(e)
		}
		res := a.Write(t.Context(), p.Change{Host: host, Proof: "operation", Before: v, Want: &w})
		if res.Status != p.Written {
			t.Fatal(res)
		}
		v, _ = a.Read(t.Context(), host)
		if !slices.ContainsFunc(v.Members, func(m p.Member) bool { return m.ID == res.ID && m.Proof == "operation" && m.Value == w }) {
			t.Fatal(v)
		}
		w.TTL = 120
		update := a.Write(t.Context(), p.Change{Host: host, ID: res.ID, Want: &w, Before: v})
		if update.ID != res.ID {
			t.Fatal(update)
		}
		v, _ = a.Read(t.Context(), host)
		del := a.Write(t.Context(), p.Change{Host: host, ID: res.ID, Before: v})
		if del.Status != p.Written || len(records) != 1 || records["manual"].Content != "192.0.2.1" {
			t.Fatal(del, records)
		}
	}
}

func TestMismatchedRecordReceipt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "GET" {
			fmt.Fprint(w, `{"success":true,"result":[{"id":"chosen","name":"a.example.com","type":"A","content":"192.0.2.1","ttl":60}]}`)
			return
		}
		fmt.Fprint(w, `{"success":true,"result":{"id":"other"}}`)
	}))
	defer srv.Close()
	a := &Adapter{[32]byte{}, cf.NewClient(option.WithBaseURL(srv.URL), option.WithAPIToken("testing"), option.WithMaxRetries(0)), "zone", "example.com"}
	v, err := a.Read(t.Context(), "a.example.com")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []*p.Value{nil, {Type: "A", Data: "192.0.2.2", TTL: 60}} {
		res := a.Write(t.Context(), p.Change{Host: "a.example.com", Before: v, ID: "chosen", Want: want})
		if res.Status != p.Conflict || res.ID != "" {
			t.Fatal("accepted contradictory record receipt")
		}
	}
}
