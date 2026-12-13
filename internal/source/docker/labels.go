package docker

import (
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/c1emon/portolan/internal/config"
	p "github.com/c1emon/portolan/internal/publication"
)

var identifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
var ErrIdentity = errors.New("docker service identity incomplete")

func identity(c Container) (string, string, error) {
	project, hasProject := c.Labels["com.docker.compose.project"]
	service, hasService := c.Labels["com.docker.compose.service"]
	var group string
	if hasProject || hasService {
		if !identifier.MatchString(project) || !identifier.MatchString(service) {
			return "", "", ErrIdentity
		}
		group = "compose:" + project + ":" + service
	}
	if id, ok := c.Labels["portolan.id"]; ok {
		if !identifier.MatchString(id) {
			return "", "", ErrIdentity
		}
		return "id:" + id, group, nil
	}
	if group != "" {
		return group, group, nil
	}
	if len(c.Names) == 0 {
		return "", "", ErrIdentity
	}
	name := strings.TrimPrefix(c.Names[0], "/")
	if !identifier.MatchString(name) {
		return "", "", ErrIdentity
	}
	return "name:" + name, "", nil
}

type Claim struct {
	Hosts           []string
	Backend, Policy string
}

// Reject Unicode before case folding: e.g. U+0130 would become ASCII i.
func hostname(v string) string {
	for i := 0; i < len(v); i++ {
		if v[i] >= 128 {
			return ""
		}
	}
	return strings.ToLower(v)
}

func list(s string, valid func(string) bool) ([]string, bool) {
	set := map[string]bool{}
	for _, v := range strings.Split(s, ",") {
		v = strings.TrimSpace(v)
		if !valid(v) {
			return nil, false
		}
		set[v] = true
	}
	return slices.Sorted(maps.Keys(set)), true
}

func declaration(l map[string]string, t config.Traefik) (Claim, string) {
	switch l["portolan.enable"] {
	case "false":
		return Claim{}, "disabled"
	case "true":
	default:
		return Claim{}, "missing or invalid portolan.enable"
	}
	c := Claim{Backend: l["portolan.backend"], Policy: l["portolan.policy"]}
	for _, key := range []string{"portolan.backend", "portolan.policy"} {
		if v, ok := l[key]; ok && !p.Host(v) {
			return Claim{}, "invalid " + key
		}
	}
	explicit, hasHosts := l["portolan.hostnames"]
	selected, hasRouters := l["portolan.routers"]
	if hasHosts {
		var ok bool
		c.Hosts, ok = list(hostname(explicit), p.Host)
		if !ok || hasRouters {
			return Claim{}, "invalid portolan.hostnames or conflicting routers"
		}
		return c, ""
	}
	if !t.Enabled {
		return Claim{}, "traefik discovery disabled"
	}
	labels := map[string]string{}
	names := map[string]bool{}
	const prefix = "traefik.http.routers."
	for key, value := range l {
		k := strings.ToLower(key)
		if !strings.HasPrefix(k, "traefik.") {
			continue
		}
		if _, exists := labels[k]; exists {
			return Claim{}, "duplicate traefik label"
		}
		labels[k] = value
		if strings.HasPrefix(k, prefix) {
			name, _, ok := strings.Cut(strings.TrimPrefix(k, prefix), ".")
			if ok {
				names[name] = true
			}
		}
	}
	if labels["traefik.enable"] != "true" {
		return Claim{}, "traefik not enabled"
	}
	routers := slices.Sorted(maps.Keys(names))
	if hasRouters {
		var ok bool
		routers, ok = list(strings.ToLower(selected), identifier.MatchString)
		if !ok {
			return Claim{}, "invalid portolan.routers"
		}
	}
	found := hosts{}
	for _, name := range routers {
		base := prefix + name + "."
		eps, ok := list(labels[base+"entrypoints"], identifier.MatchString)
		eligible := ok && slices.ContainsFunc(eps, func(ep string) bool { return slices.Contains(t.EntryPoints, ep) }) && (!t.RequireTLS || labels[base+"tls"] == "true")
		if !eligible {
			if hasRouters {
				return Claim{}, "selected router missing or excluded"
			}
			continue
		}
		h, ok := parseRule(labels[base+"rule"])
		if !ok {
			return Claim{}, "invalid traefik rule, use portolan.hostnames"
		}
		maps.Copy(found, h)
	}
	if len(found) == 0 {
		return Claim{}, "no eligible router"
	}
	c.Hosts = slices.Sorted(maps.Keys(found))
	return c, ""
}
