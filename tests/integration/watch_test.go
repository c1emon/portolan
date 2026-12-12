package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	kfake "k8s.io/client-go/kubernetes/fake"
	gw "sigs.k8s.io/gateway-api/apis/v1"
	gfake "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/fake"
	"sigs.k8s.io/yaml"

	"github.com/c1emon/portolan/internal/agent"
	"github.com/c1emon/portolan/internal/config"
	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/publisher/caddy"
	"github.com/c1emon/portolan/internal/source/gatewayapi"
	"github.com/c1emon/portolan/internal/store"
)

type activeServer struct {
	sync.Mutex
	routes  []json.RawMessage
	version int
}

func (s *activeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.Lock()
	defer s.Unlock()
	if r.URL.Path != "/config/apps/layer4/servers/edge" {
		http.NotFound(w, r)
		return
	}
	tag := fmt.Sprintf("%q", fmt.Sprint(s.version))
	w.Header().Set("ETag", tag)
	if r.Method == "GET" {
		json.NewEncoder(w).Encode(map[string]any{"@id": "edge-device", "listen": []string{":443"}, "routes": s.routes})
		return
	}
	if r.Method != "PATCH" || r.Header.Get("If-Match") != tag {
		w.WriteHeader(412)
		return
	}
	var body struct{ Routes []json.RawMessage }
	if e := json.NewDecoder(r.Body).Decode(&body); e != nil {
		w.WriteHeader(400)
		return
	}
	s.routes = body.Routes
	s.version++
}
func eventually(t *testing.T, fn func() bool) {
	t.Helper()
	limit := time.Now().Add(10 * time.Second)
	for time.Now().Before(limit) {
		if fn() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("controller did not converge")
}
func TestWatchToPeriodicRepairAndWithdrawal(t *testing.T) {
	l := setup(t)
	active := &activeServer{routes: []json.RawMessage{json.RawMessage(`{"handle":[{"handler":"close"}]}`)}}
	admin := httptest.NewServer(active)
	defer admin.Close()
	l.ad["edge"] = &caddy.Adapter{URL: admin.URL, Server: "edge", Identity: "edge-device", Listen: ":443", Client: admin.Client(), Insert: 0}
	// This fixture starts a new controller store with its own physical bindings.
	l.db.Close()
	l.dbpath = filepath.Join(t.TempDir(), "live.db")
	l.open()
	api := &controller.API{Engine: l.engine, Wake: make(chan struct{}, 1)}
	setTokens(l, api, map[string]string{"report-token": "sea"})
	remote := httptest.NewServer(api)
	defer remote.Close()
	agentDB, e := store.Open(filepath.Join(t.TempDir(), "agent.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer agentDB.Close()
	rep := agent.Reporter{Token: "report-token", DB: agentDB, URL: remote.URL, HTTP: remote.Client()}
	bytes, e := os.ReadFile("../../examples/sea/route.yaml")
	if e != nil {
		t.Fatal(e)
	}
	var route gw.HTTPRoute
	if e = yaml.UnmarshalStrict(bytes, &route); e != nil {
		t.Fatal(e)
	}
	route.Generation = 1
	route.Status.Parents = []gw.RouteParentStatus{{ParentRef: route.Spec.ParentRefs[0], ControllerName: "example.com/sea", Conditions: []meta.Condition{{Type: "Accepted", Status: "True", ObservedGeneration: 1}}}}
	g := gfake.NewSimpleClientset(&route, &gw.GatewayClass{ObjectMeta: meta.ObjectMeta{Name: "class"}, Spec: gw.GatewayClassSpec{ControllerName: "example.com/sea"}})
	all := gw.FromNamespaces("All")
	_, e = g.GatewayV1().Gateways("gateway").Create(t.Context(), &gw.Gateway{ObjectMeta: meta.ObjectMeta{Namespace: "gateway", Name: "public"}, Spec: gw.GatewaySpec{GatewayClassName: "class", Listeners: []gw.Listener{{Name: "app-https", Port: 443, Protocol: "HTTPS", AllowedRoutes: &gw.AllowedRoutes{Namespaces: &gw.RouteNamespaces{From: &all}}}}}, Status: gw.GatewayStatus{Addresses: []gw.GatewayStatusAddress{{Value: "192.0.2.25"}}}}, meta.CreateOptions{})
	if e != nil {
		t.Fatal(e)
	}
	var settings config.Agent
	if e = config.Read("../../examples/sea/agent.json", &settings); e != nil {
		t.Fatal(e)
	}
	reader := gatewayapi.Reader{GatewayBackends: settings.GatewayBackends, Source: settings.Source, Namespaces: settings.Namespaces, Core: kfake.NewSimpleClientset(&core.Namespace{ObjectMeta: meta.ObjectMeta{Name: "fxep"}}), Gateway: g}
	ctx, cancel := context.WithCancel(t.Context())
	reconciled := make(chan error, 1)
	watched := make(chan error, 1)
	go func() { reconciled <- api.Reconcile(ctx, 40*time.Millisecond, nil) }()
	go func() {
		watched <- reader.Watch(ctx, rep.Report, func(e error) {
			if ctx.Err() == nil {
				t.Log(e)
			}
		})
	}()
	defer func() { cancel(); <-watched; <-reconciled }()
	allVerified := func() bool {
		r := l.engine.Plan(ctx)
		if len(r.Steps) != 3 {
			return false
		}
		for _, s := range r.Steps {
			if s.Action != "none" {
				return false
			}
		}
		return true
	}
	eventually(t, allVerified)
	active.Lock()
	if len(active.routes) != 2 || !strings.Contains(string(active.routes[0]), "192.0.2.25:443") {
		active.Unlock()
		t.Fatal("wrong live SNI")
	}
	active.routes = active.routes[1:]
	active.version++
	active.Unlock()
	eventually(t, allVerified)
	delete(route.Annotations, gatewayapi.Publish)
	if _, e = g.GatewayV1().HTTPRoutes(route.Namespace).Update(ctx, &route, meta.UpdateOptions{}); e != nil {
		t.Fatal(e)
	}
	eventually(t, func() bool { return len(l.engine.Plan(ctx).Steps) == 0 })
	active.Lock()
	defer active.Unlock()
	if len(active.routes) != 1 || !strings.Contains(string(active.routes[0]), "close") {
		t.Fatal("manual route was changed")
	}
}
