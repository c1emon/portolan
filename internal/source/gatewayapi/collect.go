// Package gatewayapi translates accepted Gateway API associations into publication facts.
package gatewayapi

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	core "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	gw "sigs.k8s.io/gateway-api/apis/v1"

	p "github.com/c1emon/portolan/internal/publication"
)

const Publish = "portolan.clemon.icu/publish"
const Policy = "portolan.clemon.icu/policy"

func value[T any](v *T, fallback T) T {
	if v != nil {
		return *v
	}
	return fallback
}
func parent(r gw.ParentReference, ns string) (string, string, bool) {
	g := string(value(r.Namespace, gw.Namespace(ns))) + "/" + string(r.Name)
	return g, fmt.Sprintf("%s:%s:%d", g, value(r.SectionName, ""), value(r.Port, 0)), value(r.Group, "gateway.networking.k8s.io") == "gateway.networking.k8s.io" && value(r.Kind, "Gateway") == "Gateway"
}
func allowed(l gw.Listener, g *gw.Gateway, r *gw.HTTPRoute, ns *core.Namespace, ref gw.ParentReference, host string) bool {
	if l.Protocol != "HTTP" && l.Protocol != "HTTPS" || ref.SectionName != nil && *ref.SectionName != l.Name || ref.Port != nil && *ref.Port != l.Port {
		return false
	}
	if l.Hostname != nil {
		h := string(*l.Hostname)
		if h != host && !(strings.HasPrefix(h, "*.") && strings.HasSuffix(host, h[1:])) {
			return false
		}
	}
	var scope gw.FromNamespaces = "Same"
	if a := l.AllowedRoutes; a != nil {
		if len(a.Kinds) > 0 && !slices.ContainsFunc(a.Kinds, func(k gw.RouteGroupKind) bool {
			return k.Kind == "HTTPRoute" && value(k.Group, "gateway.networking.k8s.io") == "gateway.networking.k8s.io"
		}) {
			return false
		}
		if n := a.Namespaces; n != nil {
			scope = value(n.From, "Same")
			if scope == "Selector" {
				sel, e := meta.LabelSelectorAsSelector(n.Selector)
				return e == nil && ns != nil && sel.Matches(labels.Set(ns.Labels))
			}
		}
	}
	return scope == "All" || scope == "Same" && r.Namespace == g.Namespace
}

type Cluster struct {
	Routes          []gw.HTTPRoute
	Gateways        map[string]*gw.Gateway
	Classes         map[string]*gw.GatewayClass
	Namespaces      map[string]*core.Namespace
	GatewayBackends map[string]string
}

func gatewayAddresses(g *gw.Gateway) ([]string, string) {
	if g == nil || g.DeletionTimestamp != nil {
		return nil, "gateway unavailable"
	}
	var ips []string
	for _, a := range g.Status.Addresses {
		if value(a.Type, "IPAddress") != "IPAddress" {
			continue
		}
		ip, err := netip.ParseAddr(a.Value)
		if err != nil || ip.Zone() != "" {
			return nil, "invalid Gateway IP address"
		}
		ips = append(ips, ip.Unmap().String())
	}
	if len(ips) == 0 {
		return nil, "gateway has no IP address"
	}
	slices.Sort(ips)
	return slices.Compact(ips), ""
}

func (c Cluster) Collect(source string) p.Snapshot {
	s := p.Snapshot{Source: source, Synced: true}
	byGateway := make(map[string]string, len(c.GatewayBackends))
	if c.GatewayBackends != nil {
		s.Format = p.IndependentFormat
		for _, id := range slices.Sorted(maps.Keys(c.GatewayBackends)) {
			gateway := c.GatewayBackends[id]
			byGateway[gateway] = id
			ips, reason := gatewayAddresses(c.Gateways[gateway])
			s.Backends = append(s.Backends, p.Backend{Name: id, Object: gateway, Gateway: gateway, Addresses: ips, Reason: reason})
		}
	}
	for _, r := range c.Routes {
		if r.Annotations[Publish] != "true" {
			continue
		}
		for _, ref := range r.Spec.ParentRefs {
			key, id, ok := parent(ref, r.Namespace)
			if !ok {
				continue
			}
			base := p.Ref{Object: r.Namespace + "/" + r.Name, Parent: id}
			wait := func(ref p.Ref, why string) { s.Waiting = append(s.Waiting, p.Pending{Ref: ref, Reason: why}) }
			g := c.Gateways[key]
			if g == nil || g.DeletionTimestamp != nil || c.Classes[string(g.Spec.GatewayClassName)] == nil || c.Namespaces[r.Namespace] == nil {
				wait(base, "gateway, class or namespace unavailable")
				continue
			}
			controller := c.Classes[string(g.Spec.GatewayClassName)].Spec.ControllerName
			var accepted meta.Condition
			for _, ps := range r.Status.Parents {
				_, pid, valid := parent(ps.ParentRef, r.Namespace)
				if !valid || pid != id || ps.ControllerName != controller {
					continue
				}
				for _, condition := range ps.Conditions {
					if condition.Type == "Accepted" && condition.ObservedGeneration == r.Generation {
						accepted = condition
					}
				}
			}
			// A condition can stay True across reconciliations, retaining its old
			// transition time. The replacement Gateway's own current Programmed
			// status confirms that the controller has processed the new object.
			programmed := apimeta.FindStatusCondition(g.Status.Conditions, string(gw.GatewayConditionProgrammed))
			if !accepted.LastTransitionTime.IsZero() && g.CreationTimestamp.After(accepted.LastTransitionTime.Time) &&
				(programmed == nil || programmed.Status != meta.ConditionTrue || programmed.ObservedGeneration != g.Generation) {
				wait(base, "gateway recreated after route acceptance")
				continue
			}
			rejected := accepted.Status == meta.ConditionFalse && slices.Contains([]string{
				string(gw.RouteReasonNotAllowedByListeners), string(gw.RouteReasonNoMatchingListenerHostname), string(gw.RouteReasonNoMatchingParent),
			}, accepted.Reason)
			if accepted.Status != meta.ConditionTrue && !rejected {
				wait(base, "awaiting current acceptance")
				continue
			}
			var ips []string
			var addressReason string
			if c.GatewayBackends == nil {
				ips, addressReason = gatewayAddresses(g)
			}
			for _, h := range r.Spec.Hostnames {
				host := string(h)
				if !p.Host(host) {
					continue
				}
				candidate := base
				candidate.Host = host
				var matches []gw.Listener
				for _, l := range g.Spec.Listeners {
					if allowed(l, g, &r, c.Namespaces[r.Namespace], ref, host) {
						matches = append(matches, l)
					}
				}
				// Accepted is parent-wide: another hostname can keep it True even
				// after this concrete hostname stopped matching every listener.
				if len(matches) == 0 {
					continue
				}
				if len(matches) != 1 || accepted.Status != "True" {
					wait(candidate, "listener unconfirmed")
					continue
				}
				if c.GatewayBackends != nil && byGateway[key] == "" {
					wait(candidate, "gateway has no configured backend ID")
					continue
				}
				if addressReason != "" {
					wait(candidate, addressReason)
					continue
				}
				s.Ready = append(s.Ready, p.Declaration{Ref: candidate, Backend: byGateway[key], Gateway: key, Listener: string(matches[0].Name), Policy: r.Annotations[Policy], Addresses: ips})
			}
		}
	}
	sortRef := func(a, b p.Ref) int {
		return slices.Compare([]string{a.Object, a.Parent, a.Host}, []string{b.Object, b.Parent, b.Host})
	}
	slices.SortFunc(s.Ready, func(a, b p.Declaration) int { return sortRef(a.Ref, b.Ref) })
	slices.SortFunc(s.Waiting, func(a, b p.Pending) int { return sortRef(a.Ref, b.Ref) })
	return s
}
