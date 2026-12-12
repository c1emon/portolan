package integration

import (
	"context"
	"fmt"
	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
	"github.com/c1emon/portolan/internal/publisher/cloudflare"
	cf "github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/option"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
)

type reviewDNS struct {
	*markerTarget
	edge *target
}

func (a *reviewDNS) Prepare(ctx context.Context, ch pub.Change, _ bool) (func() pub.Result, pub.Result) {
	a.edge.pending = true
	return func() pub.Result { return a.Write(ctx, ch) }, pub.Result{}
}
func TestReplacementDependencyDuringPreflight(t *testing.T) {
	l, a := publishedAlias(t)
	l.ad["internal"] = &reviewDNS{a, l.targets["edge"]}
	l.policy(func(p *plan.Policy) { p.Targets["internal"] = plan.Options{DependsOn: "edge"} })
	l.run()
	if a.writes != 1 || len(a.records[host]) != 1 {
		t.Fatal("removed alias after replacement lost its entrance")
	}
}
func TestCloudflareListAfterIdentity(t *testing.T) {
	var lists, posts atomic.Int32
	var injected atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST":
			posts.Add(1)
			fmt.Fprint(w, `{"success":true,"result":{"id":"new"}}`)
		case r.URL.Path == "/zones/zone":
			if lists.Load() >= 2 {
				injected.Store(true)
			}
			fmt.Fprint(w, `{"success":true,"result":{"id":"zone","name":"example.com","account":{"id":"acct"}}}`)
		default:
			lists.Add(1)
			if injected.Load() {
				fmt.Fprint(w, `{"success":true,"result":[{"id":"manual","name":"blog.example.com","type":"CNAME","content":"manual.example.net","ttl":1}],"result_info":{"total_pages":1}}`)
			} else {
				fmt.Fprint(w, `{"success":true,"result":[],"result_info":{"total_pages":1}}`)
			}
		}
	}))
	defer srv.Close()
	l := setup(t)
	l.ad["public"] = &cloudflare.Adapter{Client: cf.NewClient(option.WithBaseURL(srv.URL), option.WithAPIToken("testing"), option.WithMaxRetries(0)), ZoneID: "zone", Zone: "example.com"}
	l.db.Close()
	l.dbpath = filepath.Join(t.TempDir(), "cf.db")
	l.open()
	l.policy(func(p *plan.Policy) { p.Targets = map[string]plan.Options{"public": {}} })
	l.accept(snap(1, route()))
	l.run()
	if !injected.Load() || posts.Load() != 0 {
		t.Fatal("stale Cloudflare POST", posts.Load())
	}
}
