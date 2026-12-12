package gatewayapi

import (
	"context"
	"slices"
	"testing"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	gw "sigs.k8s.io/gateway-api/apis/v1"
	gwfake "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned/fake"
)

func ptr[T any](x T) *T { return &x }
func fixture() Cluster {
	ns := &core.Namespace{ObjectMeta: meta.ObjectMeta{Name: "apps", Labels: map[string]string{"public": "yes"}}}
	l := gw.Listener{Name: "https", Protocol: "HTTPS", Port: 443, Hostname: ptr(gw.Hostname("*.example.com")), AllowedRoutes: &gw.AllowedRoutes{Namespaces: &gw.RouteNamespaces{From: ptr(gw.FromNamespaces("Selector")), Selector: &meta.LabelSelector{MatchLabels: map[string]string{"public": "yes"}}}}}
	g := &gw.Gateway{ObjectMeta: meta.ObjectMeta{Name: "public", Namespace: "gw"}, Spec: gw.GatewaySpec{GatewayClassName: "class", Listeners: []gw.Listener{l}}, Status: gw.GatewayStatus{Addresses: []gw.GatewayStatusAddress{{Value: "192.0.2.1"}}}}
	ref := gw.ParentReference{Namespace: ptr(gw.Namespace("gw")), Name: "public"}
	r := gw.HTTPRoute{ObjectMeta: meta.ObjectMeta{Name: "blog", Namespace: "apps", Generation: 2, Annotations: map[string]string{Publish: "true"}}}
	r.Spec.Hostnames = []gw.Hostname{"a.example.com", "b.example.com", "*.example.com"}
	r.Spec.ParentRefs = []gw.ParentReference{ref}
	r.Status.Parents = []gw.RouteParentStatus{{ParentRef: ref, ControllerName: "example.com/controller", Conditions: []meta.Condition{{Type: "Accepted", Status: "True", ObservedGeneration: 2}}}}
	return Cluster{GatewayBackends: map[string]string{"vip": "gw/public"}, Routes: []gw.HTTPRoute{r}, Gateways: map[string]*gw.Gateway{"gw/public": g}, Classes: map[string]*gw.GatewayClass{"class": {Spec: gw.GatewayClassSpec{ControllerName: "example.com/controller"}}}, Namespaces: map[string]*core.Namespace{"apps": ns}}
}
func TestAssociations(t *testing.T) {
	c := fixture()
	check := func(ready, wait int) {
		t.Helper()
		s := c.Collect("sea")
		if len(s.Ready) != ready || len(s.Waiting) != wait {
			t.Fatalf("ready/wait = %d/%d, expected %d/%d", len(s.Ready), len(s.Waiting), ready, wait)
		}
	}
	check(2, 0)
	r := &c.Routes[0]
	g := c.Gateways["gw/public"]
	g.Status.Addresses[0].Value = "2001:db8::2"
	if !slices.Equal(c.Collect("sea").Backends[0].Addresses, []string{"2001:db8::2"}) {
		t.Fatal("VIP not refreshed")
	}
	r.Generation++
	check(0, 1)
	r.Generation--
	r.Status.Parents[0].ControllerName = "other"
	check(0, 1)
	r.Status.Parents[0].ControllerName = "example.com/controller"
	second := g.Spec.Listeners[0]
	second.Name = "alternate"
	g.Spec.Listeners = append(g.Spec.Listeners, second)
	check(0, 2)
	r.Spec.ParentRefs[0].SectionName = ptr(gw.SectionName("https"))
	r.Status.Parents[0].ParentRef = r.Spec.ParentRefs[0]
	check(2, 0)
	ref := r.Spec.ParentRefs[0]
	ref.SectionName = &second.Name
	r.Spec.ParentRefs = append(r.Spec.ParentRefs, ref)
	ps := r.Status.Parents[0]
	ps.ParentRef = ref
	r.Status.Parents = append(r.Status.Parents, ps)
	check(4, 0)
	g.Spec.Listeners[1].AllowedRoutes = nil
	r.Status.Parents[1].Conditions = []meta.Condition{{Type: "Accepted", Status: "False", Reason: "NotAllowedByListeners", ObservedGeneration: 2}}
	check(2, 0)
	delete(c.Namespaces["apps"].Labels, "public")
	check(0, 0)
	r.Status.Parents[0].Conditions = r.Status.Parents[1].Conditions
	check(0, 0)
}
func TestScope(t *testing.T) {
	c := fixture()
	r := Reader{GatewayBackends: c.GatewayBackends, Source: "sea", Core: fake.NewSimpleClientset(c.Namespaces["apps"]), Gateway: gwfake.NewSimpleClientset(&c.Routes[0], &gw.GatewayClass{ObjectMeta: meta.ObjectMeta{Name: "class"}, Spec: c.Classes["class"].Spec})}
	_, err := r.Gateway.GatewayV1().Gateways("gw").Create(context.Background(), c.Gateways["gw/public"], meta.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		names []string
		want  int
	}{{nil, 2}, {[]string{"apps"}, 2}, {[]string{}, 0}, {[]string{"other"}, 0}} {
		r.Namespaces = tt.names
		scope, e := r.scope()
		if e != nil {
			t.Fatal(e)
		}
		s, e := r.read(context.Background(), scope)
		if e != nil || len(s.Ready) != tt.want || !s.Synced {
			t.Fatalf("scope %v: %v %v", tt.names, s, e)
		}
	}
	r.Namespaces = []string{""}
	if _, e := r.scope(); e == nil {
		t.Fatal("empty name became cluster-wide")
	}
}

func TestNarrowedListenerWithdrawsOnlyUnmatchedHostname(t *testing.T) {
	c := fixture()
	listener := &c.Gateways["gw/public"].Spec.Listeners[0]
	listener.Hostname = ptr(gw.Hostname("a.example.com"))
	s := c.Collect("sea")
	if len(s.Waiting) != 0 || len(s.Ready) != 1 || s.Ready[0].Host != "a.example.com" {
		t.Fatalf("narrowed listener: %+v", s)
	}
	listener.Hostname = ptr(gw.Hostname("retired.example.com"))
	condition := &c.Routes[0].Status.Parents[0].Conditions[0]
	condition.Status, condition.Reason = meta.ConditionFalse, string(gw.RouteReasonNoMatchingListenerHostname)
	s = c.Collect("sea")
	if len(s.Ready)+len(s.Waiting) != 0 {
		t.Fatalf("confirmed rejection retained old publication: %+v", s)
	}
}

func TestRecreatedGatewayResumesWithCurrentProgrammedStatus(t *testing.T) {
	c := fixture()
	g := c.Gateways["gw/public"]
	g.CreationTimestamp = meta.Unix(200, 0)
	g.Generation = 2
	r := &c.Routes[0]
	r.Generation++
	condition := &r.Status.Parents[0].Conditions[0]
	condition.ObservedGeneration = r.Generation
	condition.LastTransitionTime = meta.Unix(100, 0)
	g.Status.Addresses[0].Value = "192.0.2.35"
	g.Status.Conditions = []meta.Condition{{Type: string(gw.GatewayConditionProgrammed), Status: meta.ConditionTrue, ObservedGeneration: 1}}
	s := c.Collect("sea")
	if len(s.Ready) != 0 || len(s.Waiting) != 1 {
		t.Fatalf("unconfirmed replacement: %+v", s)
	}
	g.Status.Conditions[0].ObservedGeneration = g.Generation
	s = c.Collect("sea")
	if len(s.Waiting) != 0 || len(s.Ready) != 2 || !slices.Equal(s.Backends[0].Addresses, []string{"192.0.2.35"}) {
		t.Fatalf("replacement remained pending: %+v", s)
	}
}
