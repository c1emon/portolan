package plan

import (
	"strings"

	pub "github.com/c1emon/portolan/internal/publisher"
)

func (t Target) DNSView() string {
	if t.Type == "cloudflare" {
		return "cloudflare"
	}
	return t.Type + "/" + t.View
}

type edges map[string][]string

func (g edges) path(from, to string, seen map[string]bool) string {
	if from == to {
		return to
	}
	if seen[from] {
		return ""
	}
	seen[from] = true
	for _, next := range g[from] {
		if tail := g.path(next, to, seen); tail != "" {
			return from + " -> " + tail
		}
	}
	return ""
}

// Final intent and possible live edges must be checked separately. A move
// away from a live edge can unblock its reverse on the next observation.
func protectAliases(in Input, r *Report) {
	desired, live := map[string]edges{}, map[string]edges{}
	add := func(graph map[string]edges, id, h string, v *pub.Value) {
		if v == nil || v.Type != "CNAME" {
			return
		}
		view := in.Platform.Targets[id].DNSView()
		if graph[view] == nil {
			graph[view] = edges{}
		}
		graph[view][h] = append(graph[view][h], strings.ToLower(strings.TrimSuffix(v.Data, ".")))
	}
	for _, s := range r.Steps {
		add(desired, s.Target, s.Host, s.Want)
	}
	managed := map[[2]string][]string{}
	for _, i := range in.Inventory {
		// A managed address can drift into a CNAME under the same remote ID.
		if i.Type == "SNI" {
			continue
		}
		key := [2]string{in.Platform.Targets[i.Target].DNSView(), i.Host}
		managed[key] = append(managed[key], Group(i.Target, i.Host))
		add(live, i.Target, i.Host, i.Confirmed)
		if i.PendingWrite != nil {
			add(live, i.Target, i.Host, i.PendingWrite.Before)
			add(live, i.Target, i.Host, i.PendingWrite.After)
		}
		if i.Last.Status == pub.Unknown || i.Last.Status == pub.Written {
			add(live, i.Target, i.Host, i.Want)
			for _, m := range i.Observed.Members {
				add(live, i.Target, i.Host, &m.Value)
			}
		}
		for _, m := range in.Views[Group(i.Target, i.Host)].Members {
			if i.RemoteID != "" && i.RemoteID == m.ID || i.Proof != "" && i.Proof == m.Proof {
				add(live, i.Target, i.Host, &m.Value)
			}
		}
	}
	for n := range r.Steps {
		s := &r.Steps[n]
		if s.Type != "CNAME" || s.Want == nil || s.Action == "conflict" || s.IsSettlement() {
			continue
		}
		view := in.Platform.Targets[s.Target].DNSView()
		if path := desired[view].path(s.Want.Data, s.Host, map[string]bool{}); path != "" {
			s.Action, s.Reason = "conflict", "CNAME cycle "+s.Host+" -> "+path
		} else if s.Action == "none" {
			continue
		} else {
			// Every managed hop reachable from the proposed destination must
			// have a current observation, including hops discovered through drift.
			seen := map[string]bool{}
			path := live[view].path(s.Want.Data, s.Host, seen)
			for h := range seen {
				for _, g := range managed[[2]string{view, h}] {
					s.CNAMEChecks = append(s.CNAMEChecks, g)
					if v, ok := in.Views[g]; !ok || in.Errors[g] != "" || v.Pending || v.Conflict != "" {
						s.Action, s.Reason = "wait", "CNAME path awaiting observation of "+g
					}
				}
			}
			if path != "" {
				s.Action, s.Reason = "wait", "possible CNAME cycle "+s.Host+" -> "+path
			}
		}
	}
}

// DirectDNS selects a single authoritative target before considering its
// availability. An unavailable child zone cannot fall back to its parent.
func (f Platform) DirectDNS(id, host string) string {
	t := f.Targets[id]
	best, selected := -1, ""
	for other, c := range f.Targets {
		if c.Type == "caddy" || c.DNSView() != t.DNSView() || host != c.Zone && !strings.HasSuffix(host, "."+c.Zone) {
			continue
		}
		if c.Zone == t.Zone && other != id {
			continue
		}
		if len(c.Zone) > best {
			best, selected = len(c.Zone), other
		} else if len(c.Zone) == best {
			selected = ""
		}
	}
	return selected
}

func (i Item) unknownAliasDelete() bool {
	return i.Type == "CNAME" && i.Action == "delete" && i.Attempt != "" && i.Want == nil && i.Last.Status == pub.Unknown
}

// An administrator can attest termination only against an unambiguous
// absence or the unchanged managed record. This never authorizes a write.
func (i Item) settlement(v pub.View) string {
	if i.Type != "CNAME" || i.Attempt == "" || i.Last.Status != pub.Unknown || v.Pending || v.Conflict != "" {
		return ""
	}
	if len(v.Members) == 0 && i.unknownAliasDelete() {
		return "confirm-delete"
	}
	if len(v.Members) != 1 {
		return ""
	}
	m := v.Members[0]
	if i.RemoteID == "" || m.ID != i.RemoteID || i.Proof == "" || m.Proof != i.Proof || i.Confirmed == nil || m.Value != *i.Confirmed {
		return ""
	}
	if i.unknownAliasDelete() {
		return "confirm-delete"
	}
	if i.Action == "update" && i.Want != nil && m.Value != *i.Want {
		return "confirm-update"
	}
	return ""
}

// IsSettlement identifies manual, local-only acknowledgements.
func (s Step) IsSettlement() bool {
	return s.Action == "confirm-delete" || s.Action == "confirm-update"
}

// A new RFC 2136 slot must not bypass an unresolved sibling. Marker
// recovery has already consumed any verified after-image before this check.
func (i Item) unsettledAlias(v pub.View) bool {
	if i.Type != "CNAME" || i.Action == "" || i.Last.Status != pub.Unknown && i.Last.Status != pub.Written {
		return false
	}
	if i.Action == "create" {
		// Leave the original slot available for unowned resolution. Hold other
		// intents separately until this attempt's identity has been observed.
		return false
	}
	if i.PendingWrite != nil {
		return true
	}
	if i.Action == "delete" {
		// An empty pending view already classifies as verify, never forget.
		return i.Last.Status == pub.Unknown || len(v.Members) != 0
	}
	if v.Pending {
		return true
	}
	for _, m := range v.Members {
		if i.Want != nil && m.Value == *i.Want && m.ID == i.RemoteID {
			return false
		}
	}
	return true
}
