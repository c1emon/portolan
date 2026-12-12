package gatewayapi

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	p "github.com/c1emon/portolan/internal/publication"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	gw "sigs.k8s.io/gateway-api/apis/v1"
	gwfake "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/fake"
)

func TestGatewayBackendMapping(t *testing.T) {
	for _, mapping := range []map[string]string{
		nil, {}, {"bad/id": "gw/public"}, {"edge": "public"}, {"edge": "gw/extra/public"}, {"edge": "gw/public", "other": "gw/public"},
	} {
		if (Reader{GatewayBackends: mapping}).Validate() == nil {
			t.Fatalf("accepted invalid mapping %v", mapping)
		}
	}
	c := fixture()
	c.GatewayBackends = map[string]string{"edge": "gw/public"}
	g := c.Gateways["gw/public"]
	g.Status.Addresses = []gw.GatewayStatusAddress{{Value: "192.0.2.1"}, {Value: "bad"}}
	s := c.Collect("sea")
	if len(s.Backends) != 1 || s.Backends[0].Reason == "" || len(s.Backends[0].Addresses) != 0 ||
		len(s.Ready) != 2 || s.Ready[0].Backend != "edge" || len(s.Ready[0].Addresses) != 0 {
		t.Fatalf("invalid address must hold backend separately from accepted route: %+v", s)
	}

	c.GatewayBackends = map[string]string{}
	s = c.Collect("sea")
	if s.Format != p.IndependentFormat || len(s.Backends) != 0 || len(s.Waiting) != 2 || len(s.Ready) != 0 {
		t.Fatalf("route with unmapped Gateway lost diagnostics: %+v", s)
	}
}

func TestIndependentGatewayWatchAfterNamespaceShrink(t *testing.T) {
	c := fixture()
	g := c.Gateways["gw/public"]
	client := gwfake.NewSimpleClientset(&c.Routes[0], &gw.GatewayClass{ObjectMeta: meta.ObjectMeta{Name: "class"}, Spec: c.Classes["class"].Spec})
	gateways := client.GatewayV1().Gateways(g.Namespace)
	if _, err := gateways.Create(t.Context(), g, meta.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	reader := Reader{Gateway: client, Core: fake.NewSimpleClientset(c.Namespaces["apps"]), Source: "sea", Namespaces: []string{"apps"}, GatewayBackends: map[string]string{"edge": "gw/public"}}
	s, err := reader.read(t.Context(), reader.Namespaces)
	if err != nil || len(s.Ready) != 2 || len(s.Backends) != 1 || s.Ready[0].Backend != "edge" {
		t.Fatalf("before shrink: %+v, %v", s, err)
	}
	reader.Namespaces = []string{}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reports := make(chan p.Snapshot, 1)
	done := make(chan error, 1)
	failures := make(chan error, 1)
	go func() {
		done <- reader.Watch(ctx, func(ctx context.Context, s p.Snapshot) error {
			select {
			case reports <- s:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}, func(e error) {
			select {
			case failures <- e:
			case <-ctx.Done():
			}
		})
	}()
	defer func() {
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("watch: %v", err)
		}
	}()
	await := func(ip string) {
		t.Helper()
		for {
			select {
			case s := <-reports:
				if len(s.Ready)+len(s.Waiting) != 0 || len(s.Backends) != 1 || s.Backends[0].Gateway != "gw/public" {
					t.Fatalf("empty route scope stopped independent observation: %+v", s)
				}
				b := s.Backends[0]
				if ip != "" && slices.Equal(b.Addresses, []string{ip}) || ip == "" && b.Reason != "" && len(b.Addresses) == 0 {
					return
				}
			case e := <-failures:
				t.Fatal(e)
			case <-ctx.Done():
				t.Fatalf("waiting for backend %q: %v", ip, ctx.Err())
			}
		}
	}
	await("192.0.2.1")
	g.Status.Addresses[0].Value = "192.0.2.25"
	if _, err := gateways.UpdateStatus(ctx, g, meta.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	await("192.0.2.25")
	if err := gateways.Delete(ctx, g.Name, meta.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	await("")
}
