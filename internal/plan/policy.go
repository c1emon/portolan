package plan

import (
	"fmt"
	"math"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
	"github.com/c1emon/portolan/internal/publisher/rfc2136"
)

type Record struct {
	Mode, Target, Source string
	Addresses            []string
}
type Options struct {
	Record    *Record
	TTL       *int
	Proxied   *bool
	DependsOn string
}
type Target struct {
	Type, Zone, View string
	Port             int
	Defaults         Options
}
type Policy struct {
	Mode    string
	Retired bool
	Targets map[string]Options
}
type Binding struct {
	Source, Gateway, Listener, DefaultPolicy string
	AllowedPolicies                          []string
	Entrance, DefaultBackend                 string
	AllowedBackends                          []string
	AllowedDomains                           []string `json:"allowedDomains,omitzero"`
}
type BackendSource struct{ Source, Gateway string }
type Platform struct {
	BackendSources map[string]BackendSource
	Targets        map[string]Target
	Policies       map[string]Policy
	Bindings       []Binding
}
type Claim struct {
	Source        string
	BackendObject string
	Version       string
	p.Declaration
}
type Reference struct {
	CNAME                                                               string `json:",omitempty"`
	RequireBackend                                                      bool   `json:",omitempty"`
	InheritRoute                                                        bool   `json:",omitempty"`
	Version                                                             string
	Source, Object, Parent, Policy, Gateway, Listener, EntranceID, Path string
	Backend, BackendObject                                              string        `json:",omitempty"`
	BackendOwner                                                        BackendSource `json:",omitzero"`
}

func (c Claim) Reference(policy string) Reference {
	return Reference{CNAME: c.CNAME, RequireBackend: c.RequireBackend, InheritRoute: c.InheritRoute, Version: c.Version, Source: c.Source, Object: c.Object, Parent: c.Parent, Policy: policy, Gateway: c.Gateway, Listener: c.Listener, EntranceID: c.EntranceID, Path: c.Path}
}

func (f Platform) Reference(c Claim, policy string) Reference {
	ref := c.Reference(policy)
	if c.Backend != "" {
		ref.Backend, ref.BackendObject = c.Backend, c.BackendObject
		ref.BackendOwner = f.BackendSources[c.Backend]
	}
	return ref
}

type Intent struct {
	Target, Host, Type, Mode, DependsOn, Zone, View string
	Values                                          []pub.Value
	Refs                                            []Reference
}

func Merge(base, over Options) Options {
	if over.Record != nil {
		base.Record = over.Record
	}
	if over.TTL != nil {
		base.TTL = over.TTL
	}
	if over.Proxied != nil {
		base.Proxied = over.Proxied
	}
	if over.DependsOn != "" {
		base.DependsOn = over.DependsOn
	}
	return base
}
func (f Platform) BindingFor(c Claim) (Binding, error) {
	var match Binding
	count := 0
	for _, b := range f.Bindings {
		if c.Source == b.Source && c.Gateway == b.Gateway && c.Listener == b.Listener {
			match = b
			count++
		}
	}
	if count != 1 {
		return Binding{}, fmt.Errorf("expected one source/listener binding, found %d", count)
	}
	return match, nil
}
func (b Binding) SelectBackend(ref string) (string, error) {
	if ref == "" {
		ref = b.DefaultBackend
	}
	if ref == "" || !slices.Contains(b.AllowedBackends, ref) {
		return "", fmt.Errorf("backend not authorized")
	}
	return ref, nil
}
func (f Platform) Select(c Claim) (string, error) {
	b, err := f.BindingFor(c)
	if err != nil {
		return "", err
	}
	if !b.AllowsDomain(c.Host) {
		return "", ErrDomainDenied
	}

	name := c.Policy
	if name == "" {
		name = b.DefaultPolicy
	} else if !slices.Contains(b.AllowedPolicies, name) {
		return "", fmt.Errorf("policy not authorized")
	}
	if _, ok := f.Policies[name]; !ok {
		return "", fmt.Errorf("unavailable policy")
	}
	if c.CNAME != "" && f.Policies[name].Retired && len(f.Policies[name].Targets) == 0 {
		return name, nil
	}
	alias, edge := f.aliasMode(f.Policies[name])
	if alias && c.InheritRoute && !c.RequireBackend || alias != (c.CNAME != "") || alias && edge != c.InheritRoute {
		return "", fmt.Errorf("incompatible declaration and policy")
	}
	if !alias || c.InheritRoute && c.Backend != "" {
		if _, err := b.SelectBackend(c.Backend); err != nil {
			return "", err
		}
	}
	if alias {
		for id := range f.Policies[name].Targets {
			t := f.Targets[id]
			if t.Type != "caddy" && !strings.HasSuffix(c.Host, "."+t.Zone) {
				return "", fmt.Errorf("CNAME at zone apex or outside zone")
			}
		}
	}
	return name, nil
}
func (f Platform) aliasMode(pol Policy) (alias, edge bool) {
	for id, o := range pol.Targets {
		if f.Targets[id].Type == "caddy" {
			edge = true
		}
		if o.Record != nil && o.Record.Source == "declaration" {
			alias = true
		}
	}
	return
}
func values(t Target, o Options, backends []string) ([]pub.Value, error) {
	if t.Type == "caddy" {
		if t.Port < 1 || t.Port > 65535 || o.Record != nil || o.TTL != nil || o.Proxied != nil {
			return nil, fmt.Errorf("invalid SNI settings")
		}
		var d []string
		for _, ip := range backends {
			d = append(d, net.JoinHostPort(ip, strconv.Itoa(t.Port)))
		}
		slices.Sort(d)
		return []pub.Value{{Type: "SNI", Data: strings.Join(slices.Compact(d), ",")}}, nil
	}
	r := o.Record
	if r == nil {
		return nil, fmt.Errorf("missing DNS mode")
	}
	ttl := 60
	if t.Type == "cloudflare" {
		ttl = 1
	}
	if o.TTL != nil {
		ttl = *o.TTL
	}
	if t.Type == "rfc2136" && (ttl < 1 || ttl > math.MaxInt32) {
		return nil, fmt.Errorf("RFC 2136 TTL must be between 1 and 2147483647")
	}
	proxy := o.Proxied != nil && *o.Proxied
	if ttl < 1 || t.Type == "cloudflare" && (ttl != 1 && (ttl < 60 || ttl > 86400) || proxy && ttl != 1) || t.Type != "cloudflare" && o.Proxied != nil {
		return nil, fmt.Errorf("invalid TTL or proxy setting")
	}
	if r.Mode == "cname" && p.Host(r.Target) && r.Source == "" && len(r.Addresses) == 0 {
		if _, e := netip.ParseAddr(r.Target); e == nil {
			return nil, fmt.Errorf("CNAME requires a hostname")
		}
		return []pub.Value{{Type: "CNAME", Data: r.Target, TTL: ttl, Proxied: proxy}}, nil
	}
	if r.Mode != "address" || r.Target != "" {
		return nil, fmt.Errorf("invalid DNS record mode")
	}
	ips := r.Addresses
	if r.Source == "backend" && len(ips) == 0 {
		ips = backends
	} else if r.Source != "platform" || len(ips) == 0 {
		return nil, fmt.Errorf("invalid address source")
	}
	var out []pub.Value
	for _, v := range ips {
		ip, e := netip.ParseAddr(v)
		if e != nil || ip.Zone() != "" || t.Type == "rfc2136" && ip.Is4In6() {
			return nil, fmt.Errorf("invalid address")
		}
		typ := "AAAA"
		if ip.Is4() {
			typ = "A"
		}
		out = append(out, pub.Value{Type: typ, Data: ip.String(), TTL: ttl, Proxied: proxy})
	}
	slices.SortFunc(out, func(a, b pub.Value) int { return strings.Compare(a.Data, b.Data) })
	return slices.Compact(out), nil
}
func (f Platform) Validate(caps map[string][]string) error {
	for id, t := range f.Targets {
		if r := t.Defaults.Record; r != nil && r.Source == "declaration" {
			return fmt.Errorf("declaration requires explicit policy override")
		}
		if !p.Host(id) || len(caps[id]) == 0 || t.Type != "caddy" && !p.Host(t.Zone) {
			return fmt.Errorf("invalid target %s", id)
		}
	}
	for name, pol := range f.Policies {
		if !p.Host(name) || pol.Mode != "auto" && pol.Mode != "manual" {
			return fmt.Errorf("invalid policy %s", name)
		}
		if !pol.Retired && len(pol.Targets) == 0 {
			return fmt.Errorf("policy %s requires non-empty targets", name)
		}
		alias, edge := f.aliasMode(pol)
		used := map[string]bool{}
		for id, over := range pol.Targets {
			t, ok := f.Targets[id]
			if !ok {
				return fmt.Errorf("unknown target %s", id)
			}
			o := Merge(t.Defaults, over)
			if alias && t.Type != "caddy" {
				r := over.Record
				if r == nil || r.Mode != "cname" || r.Source != "declaration" || r.Target != "" || r.Addresses != nil || edge && over.DependsOn == "" {
					return fmt.Errorf("invalid declaration policy %s", name)
				}
				used[over.DependsOn] = true
				o.Record = &Record{Mode: "cname", Target: "validation.invalid"}
			}
			vs, e := values(t, o, []string{"192.0.2.1", "2001:db8::1"})
			if e != nil {
				return fmt.Errorf("%s/%s: %w", name, id, e)
			}
			for _, v := range vs {
				if !slices.Contains(caps[id], v.Type) {
					return fmt.Errorf("%s/%s does not support %s", name, id, v.Type)
				}
			}
			if dep := o.DependsOn; dep != "" {
				if _, ok := pol.Targets[dep]; !ok || f.Targets[dep].Type != "caddy" || t.Type == "caddy" {
					return fmt.Errorf("invalid entrance dependency")
				}
			}
		}
		if alias {
			for id := range pol.Targets {
				if f.Targets[id].Type == "caddy" && !used[id] {
					return fmt.Errorf("unused alias entrance %s", id)
				}
			}
		}
	}
	for id, owner := range f.BackendSources {
		if !p.Host(id) || !p.Host(owner.Source) || owner.Gateway != "" && !p.GatewayRef(owner.Gateway) {
			return fmt.Errorf("invalid backend source for %q", id)
		}
	}
	seen := map[[3]string]bool{}
	for _, b := range f.Bindings {
		key := [3]string{b.Source, b.Gateway, b.Listener}
		if seen[key] {
			return fmt.Errorf("duplicate binding for %s/%s/%s", b.Source, b.Gateway, b.Listener)
		}
		seen[key] = true
		if err := b.validateDomains(); err != nil {
			return err
		}
		if !p.Host(b.Source) || (b.Gateway == "") != (b.Listener == "") || (b.Gateway != "" && !p.GatewayRef(b.Gateway)) || !p.Host(b.Entrance) {
			return fmt.Errorf("invalid entrance binding for %s", b.Source)
		}
		requiresDefault := b.DefaultBackend != ""
		for _, name := range b.AllowedPolicies {
			alias, _ := f.aliasMode(f.Policies[name])
			requiresDefault = requiresDefault || !alias && !f.Policies[name].Retired
		}
		if _, err := b.SelectBackend(""); requiresDefault && err != nil {
			return fmt.Errorf("binding %s: default %w", b.Source, err)
		}
		for _, id := range b.AllowedBackends {
			if _, ok := f.BackendSources[id]; !ok {
				return fmt.Errorf("binding %s references unknown backend %s", b.Source, id)
			}
		}
		if !slices.Contains(b.AllowedPolicies, b.DefaultPolicy) {
			return fmt.Errorf("binding %s: default policy not authorized", b.Source)
		}
		for _, name := range append(slices.Clone(b.AllowedPolicies), b.DefaultPolicy) {
			if _, ok := f.Policies[name]; !ok {
				return fmt.Errorf("binding references unavailable policy")
			}
		}
	}
	return nil
}
func (f Platform) Resolve(c Claim, name string) ([]Intent, error) {
	// Ownership transfer requires every destination target to be valid.
	return f.ResolveTargets(c, name, nil)
}

func targetGroups(c Claim, t Target, o Options) (map[string][]pub.Value, error) {
	if t.Type != "caddy" && c.Host != t.Zone && !strings.HasSuffix(c.Host, "."+t.Zone) {
		return nil, fmt.Errorf("name outside target zone")
	}
	if t.Type == "rfc2136" {
		if err := rfc2136.ValidateHost(c.Host, t.Zone); err != nil {
			return nil, err
		}
	}
	if t.Type == "caddy" && c.Port != 0 {
		t.Port = c.Port
	}
	if o.Record != nil && o.Record.Source == "declaration" {
		o.Record = &Record{Mode: "cname", Target: c.CNAME}
	}
	vs, err := values(t, o, c.Addresses)
	if err != nil {
		return nil, err
	}
	groups := map[string][]pub.Value{}
	for _, v := range vs {
		if t.Type == "rfc2136" && c.Host == t.Zone && v.Type == "CNAME" {
			return nil, fmt.Errorf("RFC 2136 zone apex cannot be a CNAME")
		}
		if v.Type == "CNAME" && v.Data == c.Host {
			return nil, fmt.Errorf("CNAME points to itself")
		}
		groups[v.Type] = append(groups[v.Type], v)
	}
	return groups, nil
}

// ResolveTargets isolates an invalid RFC 2136 owner when the caller can
// hold that target without discarding the other authorized intents.
func (f Platform) ResolveTargets(c Claim, name string, holdDNS func(string, error)) ([]Intent, error) {
	pol := f.Policies[name]
	if pol.Retired {
		return nil, nil
	}
	var out []Intent
	for id, over := range pol.Targets {
		t := f.Targets[id]
		o := Merge(t.Defaults, over)
		groups, err := targetGroups(c, t, o)
		if err != nil {
			if t.Type == "rfc2136" && holdDNS != nil {
				holdDNS(id, err)
				continue
			}
			return nil, err
		}
		ref := f.Reference(c, name)
		for typ, set := range groups {
			out = append(out, Intent{Target: id, Host: c.Host, Type: typ, Mode: pol.Mode, DependsOn: o.DependsOn, Zone: t.Zone, View: t.View, Values: set, Refs: []Reference{ref}})
		}
	}
	return out, nil
}
