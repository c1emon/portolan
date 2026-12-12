package integration

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/c1emon/portolan/internal/agent"
	"github.com/c1emon/portolan/internal/config"
	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	fileprovider "github.com/c1emon/portolan/internal/source/file"
	"github.com/c1emon/portolan/internal/source/gatewayapi"
	"github.com/c1emon/portolan/internal/store"
	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	kfake "k8s.io/client-go/kubernetes/fake"
	gw "sigs.k8s.io/gateway-api/apis/v1"
	gfake "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/fake"
	"sigs.k8s.io/yaml"
)

func TestFileTransferRetainsGatewayAfterLastRouteExits(t *testing.T) {
	l := setup(t)
	independent(l)
	api := &controller.API{Engine: l.engine}
	setTokens(l, api, map[string]string{"sea-token": "sea", "file-token": "file"})
	server := httptest.NewServer(api)
	defer server.Close()
	reporter := func(source string) agent.Reporter {
		db, err := store.Open(filepath.Join(t.TempDir(), source+".db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return agent.Reporter{DB: db, Token: source + "-token", URL: server.URL, HTTP: server.Client()}
	}

	route, gateway, class := seaObjects(t)
	const seaOnly = "sea-only.example.com"
	route.Spec.Hostnames = append(route.Spec.Hostnames, seaOnly)
	client := gfake.NewSimpleClientset(route, class)
	gateways := client.GatewayV1().Gateways("gateway")
	gateway, err := gateways.Create(l.ctx, gateway, meta.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	reader := gatewayapi.Reader{Gateway: client, Core: kfake.NewSimpleClientset(&core.Namespace{ObjectMeta: meta.ObjectMeta{Name: route.Namespace}}), Source: "sea", Namespaces: []string{route.Namespace}, GatewayBackends: map[string]string{"vip": "gateway/public"}}
	ctx, cancel := context.WithCancel(l.ctx)
	defer cancel()
	done := make(chan error, 1)
	sea := reporter("sea")
	go func() {
		done <- reader.Watch(ctx, sea.Report, func(err error) {
			if ctx.Err() == nil {
				t.Errorf("Sea report: %v", err)
			}
		})
	}()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("Sea watch: %v", err)
		}
	}()
	awaitSea := func(routes int, address string) {
		t.Helper()
		eventually(t, func() bool {
			s := stateOf(t, l).Sources["sea"].Snapshot
			if len(s.Ready) != routes || len(s.Backends) != 1 {
				return false
			}
			b := s.Backends[0]
			if address == "" {
				return b.Reason != "" && len(b.Addresses) == 0
			}
			return slices.Equal(b.Addresses, []string{address})
		})
	}
	awaitSea(2, "192.0.2.1")
	l.run()
	for id, target := range l.targets {
		if len(target.records[host]) != 1 || len(target.records[seaOnly]) != 1 {
			t.Fatalf("missing initial Sea publication at %s", id)
		}
	}
	path := filepath.Join(t.TempDir(), "services.yaml")
	if err := os.WriteFile(path, []byte("publications:\n  - hostname: "+host+"\n    backend: vip\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := (fileprovider.Reader{Source: "file", Path: path}).Read()
	if err != nil {
		t.Fatal(err)
	}
	file := reporter("file")
	if err := file.Report(ctx, s); err != nil {
		t.Fatal(err)
	}
	prevWrites := map[string]int{}
	for id, target := range l.targets {
		prevWrites[id] = target.writes
	}
	entry := (plan.Reference{EntranceID: "edge"}).Entrance(host)
	if err := l.engine.Transfer(ctx, entry, "sea", "file"); err != nil {
		t.Fatal(err)
	}
	l.run()
	for id, target := range l.targets {
		if target.writes != prevWrites[id] {
			t.Fatalf("ownership-only transfer caused %s write", id)
		}
	}
	state := stateOf(t, l)
	if state.Owners[entry] != "file" || state.PreviousOwners[entry] != "sea" {
		t.Fatalf("wrong transfer history for %s", entry)
	}

	if err := client.GatewayV1().HTTPRoutes(route.Namespace).Delete(ctx, route.Name, meta.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	gateway.Status.Addresses = nil
	if _, err := gateways.UpdateStatus(ctx, gateway, meta.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitSea(0, "")
	report := l.run()
	if !strings.Contains(strings.Join(report.Issues, " "), "vip") {
		t.Fatalf("missing backend wait reason: %+v", report)
	}
	for _, step := range report.Steps {
		if step.Host == host && step.Action != "wait" {
			t.Fatalf("existing File publication should wait for its backend: %+v", step)
		}
	}
	for id, target := range l.targets {
		if len(target.records[seaOnly]) != 0 || len(target.records[host]) != 1 {
			t.Fatalf("%s did not withdraw just the Sea-only name: %+v", id, target.records)
		}
	}
	gateway.Status.Addresses = []gw.GatewayStatusAddress{{Value: "192.0.2.25"}}
	if _, err := gateways.UpdateStatus(ctx, gateway, meta.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	awaitSea(0, "192.0.2.25")
	l.run()
	if l.targets["edge"].records[host][0].Data != "192.0.2.25:443" || l.targets["internal"].records[host][0].Data != "192.0.2.25" || l.targets["public"].records[host][0].Data != "ingress.example.net" {
		t.Fatal("SNI and DNS did not converge using their configured address sources")
	}
	for _, step := range l.engine.Plan(ctx).Steps {
		if step.Host != host || step.Action != "none" || len(step.Refs) != 1 || step.Refs[0].Source != "file" || step.Refs[0].Path != path {
			t.Fatalf("unexpected remaining step: %+v", step)
		}
	}
}

func seaObjects(t *testing.T) (*gw.HTTPRoute, *gw.Gateway, *gw.GatewayClass) {
	var route gw.HTTPRoute
	raw, err := os.ReadFile("../../examples/sea/route.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.UnmarshalStrict(raw, &route); err != nil {
		t.Fatal(err)
	}
	route.Generation = 1
	route.Status.Parents = []gw.RouteParentStatus{{ParentRef: route.Spec.ParentRefs[0], ControllerName: "example.com/sea", Conditions: []meta.Condition{{Type: "Accepted", Status: "True", ObservedGeneration: 1}}}}
	all := gw.NamespacesFromAll
	gateway := &gw.Gateway{
		ObjectMeta: meta.ObjectMeta{Name: "public", Namespace: "gateway"},
		Spec:       gw.GatewaySpec{GatewayClassName: "class", Listeners: []gw.Listener{{Name: "app-https", Protocol: "HTTPS", Port: 443, AllowedRoutes: &gw.AllowedRoutes{Namespaces: &gw.RouteNamespaces{From: &all}}}}},
		Status:     gw.GatewayStatus{Addresses: []gw.GatewayStatusAddress{{Value: "192.0.2.1"}}},
	}
	return &route, gateway, &gw.GatewayClass{ObjectMeta: meta.ObjectMeta{Name: "class"}, Spec: gw.GatewayClassSpec{ControllerName: "example.com/sea"}}
}

func TestExampleAssembly(t *testing.T) {
	for _, source := range []string{"sea", "file"} {
		for _, variant := range []string{"", "-private"} {
			t.Run(source+variant, func(t *testing.T) {
				dir := "../../examples/" + source + "/"
				l := exampleLab(t, dir+"controller"+variant+".json")
				t.Setenv("CF_DNS_TOKEN", "fixture-dns")
				t.Setenv("PORTOLAN_ADMIN_TOKEN", "fixture-admin")
				t.Setenv("PORTOLAN_SEA_TOKEN", "fixture-sea")
				t.Setenv("PORTOLAN_FILE_TOKEN", "fixture-file")
				t.Setenv("PORTOLAN_PRIVATE_TSIG", "")
				if variant != "" {
					t.Setenv("PORTOLAN_PRIVATE_TSIG", fixtureKey("private"))
				}
				if _, err := l.cfg.Tokens(); err != nil {
					t.Fatal(err)
				}
				adapters, err := l.cfg.Adapters()
				if err != nil {
					t.Fatal(err)
				}
				caps := map[string][]string{}
				for id, a := range adapters {
					caps[id] = a.Types()
				}
				if err = l.cfg.Platform.Validate(caps); err != nil {
					t.Fatal(err)
				}

				route, gateway, class := seaObjects(t)
				cluster := gatewayapi.Cluster{GatewayBackends: map[string]string{"sea-gateway": "gateway/public"}, Routes: []gw.HTTPRoute{*route}, Gateways: map[string]*gw.Gateway{"gateway/public": gateway}, Classes: map[string]*gw.GatewayClass{"class": class}, Namespaces: map[string]*core.Namespace{route.Namespace: {}}}
				addresses := map[string]string{host: "192.0.2.1"}
				if source == "file" {
					var agentCfg config.Agent
					if err := config.Read(dir+"sea-agent.json", &agentCfg); err != nil {
						t.Fatal(err)
					}
					cluster.GatewayBackends = agentCfg.GatewayBackends
					cluster.Routes = nil
					var fileCfg config.Agent
					if err := config.Read(dir+"agent.json", &fileCfg); err != nil {
						t.Fatal(err)
					}
					file, err := (fileprovider.Reader{Source: fileCfg.Source, Path: filepath.Join("../..", fileCfg.Path)}).Read()
					if err != nil {
						t.Fatal(err)
					}
					file.Version = 1
					l.accept(file)
					addresses["wiki.example.com"] = "192.0.2.25"
				}
				sea := cluster.Collect("sea")
				sea.Version = 1
				l.accept(sea)
				want := map[string]string{}
				for h, ip := range addresses {
					port := "443"
					if h == "wiki.example.com" {
						port = "8443"
					}
					want["edge/"+h+"/SNI"] = ip + ":" + port
					want["public/"+h+"/CNAME"] = "ingress.example.net"
					if variant != "" {
						want["private-auth/"+h+"/A"] = ip
					}
				}
				r := l.engine.Plan(l.ctx)
				if len(r.Issues) != 0 || len(r.Steps) != len(want) {
					t.Fatalf("issues %v, steps %d", r.Issues, len(r.Steps))
				}
				for _, s := range r.Steps {
					key := s.Target + "/" + s.Host + "/" + s.Type
					dep := ""
					if s.Target == "public" {
						dep = "edge"
					}
					if s.Want == nil || s.Want.Data != want[key] || s.DependsOn != dep || s.Action != "create" || s.Target == "private-auth" && (s.Zone != "example.com" || s.View == "" || l.cfg.Platform.Targets[s.Target].Type != "rfc2136") {
						t.Fatalf("%s: %+v", key, s)
					}
					delete(want, key)
				}
				l.run()
				l.restart()
				after := l.engine.Plan(l.ctx)
				if len(after.Issues) != 0 || len(after.Steps) != len(r.Steps) {
					t.Fatalf("restart issues %v, steps %d", after.Issues, len(after.Steps))
				}
				for _, s := range after.Steps {
					if s.Action != "none" {
						t.Fatal(s)
					}
				}
			})
		}
	}
}
