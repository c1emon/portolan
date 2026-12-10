package gatewayapi

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	coreinf "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	gw "sigs.k8s.io/gateway-api/apis/v1"
	client "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
	inf "sigs.k8s.io/gateway-api/pkg/client/informers/externalversions/apis/v1"

	p "github.com/c1emon/portolan/internal/publication"
)

type Reader struct {
	Core            kubernetes.Interface
	Gateway         client.Interface
	Namespaces      []string
	GatewayBackends map[string]string
	Source          string
}

func (r Reader) scope() ([]string, error) {

	seen := make(map[string]bool)
	for id, gateway := range r.GatewayBackends {
		ns, name, ok := strings.Cut(gateway, "/")
		if !p.Host(id) || !ok || len(validation.IsDNS1123Label(ns)) != 0 || len(validation.IsDNS1123Subdomain(name)) != 0 {
			return nil, fmt.Errorf("invalid gatewayBackends backend ID or namespace/name")
		}
		if seen[gateway] {
			return nil, fmt.Errorf("gateway %s maps to multiple backend IDs", gateway)
		}
		seen[gateway] = true
	}
	if r.Namespaces == nil {
		return []string{""}, nil
	}
	for i, n := range r.Namespaces {
		if len(validation.IsDNS1123Label(n)) != 0 || slices.Contains(r.Namespaces[:i], n) {
			return nil, fmt.Errorf("invalid namespace scope")
		}
	}
	return r.Namespaces, nil
}

// Watch coalesces notifications. Each collection reads complete lists so a stale
// watch cache after RBAC changes cannot turn a partial read into withdrawals.
func (r Reader) Watch(ctx context.Context, report func(context.Context, p.Snapshot) error, onError func(error)) error {
	scope, e := r.scope()
	if e != nil {
		return e
	}
	changed := make(chan struct{}, 1)
	notify := func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	var watches []cache.SharedIndexInformer
	if len(scope) > 0 || len(r.GatewayBackends) > 0 {
		watches = append(watches, inf.NewGatewayInformer(r.Gateway, "", 0, nil))
	}
	if len(scope) > 0 {
		watches = append(watches, inf.NewGatewayClassInformer(r.Gateway, 0, nil), coreinf.NewNamespaceInformer(r.Core, 0, nil))
	}
	for _, ns := range scope {
		watches = append(watches, inf.NewHTTPRouteInformer(r.Gateway, ns, 0, nil))
	}
	for _, w := range watches {
		_, e = w.AddEventHandler(cache.ResourceEventHandlerFuncs{AddFunc: func(any) { notify() }, UpdateFunc: func(any, any) { notify() }, DeleteFunc: func(any) { notify() }})
		if e != nil {
			return e
		}
		go w.Run(ctx.Done())
	}
	for _, w := range watches {
		if !cache.WaitForCacheSync(ctx.Done(), w.HasSynced) {
			return ctx.Err()
		}
	}
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	notify()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		case <-ticker.C:
		}
		s, e := r.read(ctx, scope)
		if e == nil {
			e = report(ctx, s)
		}
		if e != nil {
			onError(e)
		}
	}
}
func (r Reader) read(ctx context.Context, scope []string) (p.Snapshot, error) {
	c := Cluster{GatewayBackends: r.GatewayBackends, Gateways: map[string]*gw.Gateway{}, Classes: map[string]*gw.GatewayClass{}, Namespaces: map[string]*core.Namespace{}}
	if len(scope) == 0 && len(r.GatewayBackends) == 0 {
		return c.Collect(r.Source), nil
	}
	var empty p.Snapshot
	opts := meta.ListOptions{}
	g := r.Gateway.GatewayV1()
	for _, ns := range scope {
		rs, e := g.HTTPRoutes(ns).List(ctx, opts)
		if e != nil {
			return empty, e
		}
		c.Routes = append(c.Routes, rs.Items...)
	}
	gs, e := g.Gateways("").List(ctx, opts)
	if e != nil {
		return empty, e
	}
	for i := range gs.Items {
		v := &gs.Items[i]
		c.Gateways[v.Namespace+"/"+v.Name] = v
	}
	if len(scope) == 0 {
		return c.Collect(r.Source), nil
	}
	cs, e := g.GatewayClasses().List(ctx, opts)
	if e != nil {
		return empty, e
	}
	for i := range cs.Items {
		v := &cs.Items[i]
		c.Classes[v.Name] = v
	}
	ns, e := r.Core.CoreV1().Namespaces().List(ctx, opts)
	if e != nil {
		return empty, e
	}
	for i := range ns.Items {
		v := &ns.Items[i]
		c.Namespaces[v.Name] = v
	}
	return c.Collect(r.Source), nil
}

func (r Reader) Validate() error {
	_, err := r.scope()
	return err
}
