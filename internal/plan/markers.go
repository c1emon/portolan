package plan

import (
	"maps"
	"slices"
	"strings"

	pub "github.com/c1emon/portolan/internal/publisher"
)

// Mutation survives a lost receipt. Nil images mean absence of this proof.
// Adoption additionally selects a specific unmarked before-image.
type Mutation struct {
	Before, After           *pub.Value
	Selected, Authorization string
	Keys                    []string
}

func sameData(a, b pub.Value) bool { return a.Type == b.Type && a.Data == b.Data }

// Recover against a private inventory. A read-only plan must never settle
// pending evidence on disk, or expose partial recovery of a shared update.
func recoverMarkers(in *Input, report *Report) {
	in.Inventory = maps.Clone(in.Inventory)
	groups := map[string][]string{}
	for key, i := range in.Inventory {
		if in.Platform.Targets[i.Target].Type == "rfc2136" {
			name := Group(i.Target, i.Host)
			groups[name] = append(groups[name], key)
		}
	}
	for g, v := range in.Views {
		target, _, _ := strings.Cut(g, "/")
		if in.Platform.Targets[target].Type != "rfc2136" || in.Errors[g] != "" || v.Conflict != "" {
			continue
		}
		changes, why := checkMarkers(v, groups[g], in.Inventory)
		if why != "" {
			v.Conflict = why
			in.Views[g] = v
			continue
		}
		for k, i := range changes {
			if report.Recovered == nil {
				report.Recovered = map[string]Item{}
			}
			report.Recovered[k] = i
			in.Inventory[k] = i
		}
	}
}

func checkMarkers(v pub.View, keys []string, inventory map[string]Item) (map[string]Item, string) {
	marked := map[string]pub.Member{}
	byValue := map[[2]string]pub.Member{}
	for _, m := range v.Members {
		data := [2]string{m.Type, m.Data}
		if _, ok := byValue[data]; ok {
			return nil, "duplicate DNS member"
		}
		byValue[data] = m
		if m.Proof != "" {
			if _, ok := marked[m.Proof]; ok || m.ID != m.Proof {
				return nil, "inconsistent DNS marker"
			}
			marked[m.Proof] = m
		}
	}
	changes := map[string]Item{}
	known := map[string]bool{}
	for _, key := range keys {
		i := inventory[key]
		if i.Proof == "" || known[i.Proof] || i.RemoteID != "" && i.RemoteID != i.Proof {
			return nil, "missing or duplicate inventory proof"
		}
		known[i.Proof] = true
		m, exists := marked[i.Proof]
		if i.PendingWrite == nil {
			if i.Absent && !exists && i.Confirmed == nil {
				continue
			}
			if i.Confirmed == nil || i.Confirmed.Type != i.Type {
				return nil, "missing confirmed DNS evidence"
			}
			if exists {
				if !sameData(*i.Confirmed, m.Value) {
					return nil, "DNS marker rebound to another value"
				}
			} else if _, present := byValue[[2]string{i.Type, i.Confirmed.Data}]; present {
				return nil, "DNS marker missing from tracked value"
			}
			continue
		}
		p := i.PendingWrite
		if p.Authorization == "" || !slices.Contains(p.Keys, key) {
			return nil, "incomplete pending DNS authorization"
		}
		// The selected member may change identity or disappear. All other
		// observed bindings must survive, including manual addresses and
		// siblings in a TTL-only group. Independent additions and TTL drift
		// are evaluated by the next plan, not treated as lost ownership.
		for _, old := range i.Observed.Members {
			if old.Proof == i.Proof || p.Selected != "" && old.ID == p.Selected {
				continue
			}
			got, ok := byValue[[2]string{old.Type, old.Data}]
			if !ok || got.Proof != old.Proof || got.ID != old.ID {
				return nil, "retained DNS member or ownership marker changed during pending update"
			}
		}
		before, after := true, true
		for _, k := range p.Keys {
			item := inventory[k]
			q := item.PendingWrite
			if q == nil || q.Authorization != p.Authorization || !slices.Equal(q.Keys, p.Keys) || item.Target != i.Target || item.Host != i.Host || item.Type != i.Type {
				return nil, "incomplete pending DNS update"
			}
			current, present := marked[item.Proof]
			matches := func(value, other *pub.Value, selected string) bool {
				if value != nil {
					return present && sameData(current.Value, *value)
				}
				if present || other == nil {
					return false
				}
				existing, ok := byValue[[2]string{other.Type, other.Data}]
				if selected != "" {
					return ok && existing.ID == selected && existing.Proof == ""
				}
				return !ok
			}
			before = before && matches(q.Before, q.After, q.Selected)
			after = after && matches(q.After, q.Before, "")
			if q.Before != nil && q.After != nil && !sameData(*q.Before, *q.After) {
				_, oldStillPresent := byValue[[2]string{q.Before.Type, q.Before.Data}]
				after = after && !oldStillPresent
			}
			// A TTL-only update has identical ownership on both sides.
			if q.Before != nil && q.After != nil && sameData(*q.Before, *q.After) {
				after = after && current.TTL == q.After.TTL
				before = before && current.TTL != q.After.TTL
			}
		}
		// An absent marker and value do not prove that a timed-out
		// deletion has terminated. Keep both images until confirmation.
		if i.unknownAliasDelete() && after {
			continue
		}
		if i.pendingCreate() && !exists && !after || i.Type == "CNAME" && !after && before && (i.Last.Status == pub.Unknown || i.Last.Status == pub.Written) {
			// A preimage is not a terminal receipt. Keep the original request.
			continue
		}
		if !before && !after {
			return nil, "DNS observation matches neither pending image"
		}
		if after {
			i.Confirmed = p.After
			i.RemoteID = i.Proof
			i.Last = pub.Result{ID: i.Proof, Status: pub.Verified}
		} else {
			i.Confirmed = p.Before
		}
		i.PendingWrite = nil
		i.Absent = i.Confirmed == nil
		if i.Confirmed == nil {
			// No marker remains. Keep the slot until run settles it, so stale
			// confirmations cannot be replayed on an unresolved adoption.
			i.RemoteID = ""
		}
		changes[key] = i
	}
	for proof := range marked {
		if !known[proof] {
			return nil, "unrecognized DNS marker"
		}
	}
	return changes, ""
}

// Match unchanged values before assigning vacated slots. A manual collision
// needs a separate slot so adoption cannot overwrite the prior owner's proof.
func memberSlots(in Input, v Intent) []int {
	slots := make([]int, len(v.Values))
	used := map[int]bool{}
	old := map[int]Item{}
	for _, i := range in.Inventory {
		if i.Target == v.Target && i.Host == v.Host && i.Type == v.Type {
			old[i.Slot] = i
		}
	}
	for n := range slots {
		slots[n] = -1
	}
	ordered := slices.Sorted(maps.Keys(old))
	// Reserve confirmed addresses across the whole set before assigning an
	// adopted member to a different requested address.
	match := func(value func(Item) *pub.Value) {
		for n, val := range v.Values {
			if slots[n] >= 0 {
				continue
			}
			for _, slot := range ordered {
				if used[slot] {
					continue
				}
				if want := value(old[slot]); want != nil && sameData(*want, val) {
					slots[n] = slot
					used[slot] = true
					break
				}
			}
		}
	}
	// Reserve an unresolved create's requested address, even when the
	// previous incarnation had a different confirmed address.
	match(func(i Item) *pub.Value {
		if i.pendingCreate() {
			return i.Want
		}
		return nil
	})
	match(func(i Item) *pub.Value {
		if i.pendingCreate() {
			return nil
		}
		return i.Confirmed
	})
	match(func(i Item) *pub.Value {
		if i.Action == "adopt" {
			return i.Want
		}
		return nil
	})
	for n, val := range v.Values {
		if slots[n] >= 0 {
			continue
		}
		manual := slices.ContainsFunc(in.Views[Group(v.Target, v.Host)].Members, func(m pub.Member) bool { return m.Proof == "" && sameData(val, m.Value) })
		for _, slot := range ordered {
			if old[slot].pendingCreate() || in.Platform.Targets[v.Target].Type == "cloudflare" && old[slot].Confirmed != nil {
				continue
			}
			if !used[slot] && old[slot].PendingWrite == nil && (!manual || old[slot].Confirmed == nil) {
				slots[n] = slot
				break
			}
		}
		if slots[n] < 0 {
			slot := 0
			for used[slot] || old[slot].Type != "" {
				slot++
			}
			slots[n] = slot
		}
		used[slots[n]] = true
	}
	return slots
}

func classifyMarker(s *Step, known map[string]bool, g string) {
	// Unrelated manual addresses may coexist; never offer them as substitutes.
	seen := s.Seen
	s.Seen.Members = nil
	for _, m := range seen.Members {
		if m.Proof == "" && m.Type == s.Type {
			if s.Want != nil && sameData(*s.Want, m.Value) {
				s.Action, s.Reason, s.MemberID = "adopt", "matching DNS member requires explicit adoption", m.ID
				s.Seen = seen
				return
			}
			if m.Type == "CNAME" && s.Want != nil {
				s.Action, s.Reason = "conflict", "unmanaged CNAME occupies name"
				s.Seen = seen
				return
			}
			continue
		}
		s.Seen.Members = append(s.Seen.Members, m)
	}
	classify(s, known, g)
	s.Seen = seen
}

func protectMarkers(r *Report, f Platform) {
	adopting := map[string]bool{}
	alias := map[string]bool{}
	for _, s := range r.Steps {
		if f.Targets[s.Target].Type != "rfc2136" {
			continue
		}
		g := Group(s.Target, s.Host)
		if s.Action == "adopt" {
			// A backend can switch between IPv4 and IPv6. Retain its prior
			// addresses until the replacement has an independent proof.
			adopting[g] = true
		}
		if s.Want != nil && s.Type == "CNAME" {
			alias[g] = slices.ContainsFunc(s.Seen.Members, func(m pub.Member) bool { return m.Type == "A" || m.Type == "AAAA" })
		}
	}
	for n := range r.Steps {
		s := &r.Steps[n]
		g := Group(s.Target, s.Host)
		if alias[g] && s.Action != "conflict" && (s.Action == "delete" || s.Type == "CNAME" && s.Action == "wait") {
			s.Action, s.Reason = "conflict", "withdraw addresses separately before creating CNAME; name availability cannot be proven"
		} else if adopting[g] && (s.Action == "delete" || s.Action == "update" && s.Confirmed != nil && !sameData(*s.Confirmed, *s.Want)) {
			s.Action, s.Reason = "wait", "retain prior DNS member until explicit adoption"
		}
	}
}

// Stage address changes at the current TTL. Only once membership is stable
// can a single authorization cover the complete TTL replacement.
func planTTL(r *Report, f Platform) {
	sets := map[string][]int{}
	for n, s := range r.Steps {
		if f.Targets[s.Target].Type == "rfc2136" && s.Type != "CNAME" {
			key := Group(s.Target, s.Host) + "/" + s.Type
			sets[key] = append(sets[key], n)
		}
	}
	for key, indices := range sets {
		var ttl, count int
		manual := false
		for _, m := range r.Steps[indices[0]].Seen.Members {
			if m.Type == r.Steps[indices[0]].Type {
				ttl = m.TTL
				count++
				manual = manual || m.Proof == ""
			}
		}
		if count == 0 {
			continue
		}
		var updates []int
		moving := false
		for _, n := range indices {
			s := &r.Steps[n]
			switch s.Action {
			case "forget", "none":
				continue
			case "create", "update":
				if s.Action == "update" && s.Confirmed != nil && sameData(*s.Confirmed, *s.Want) {
					updates = append(updates, n)
					continue
				}
				if s.Want.TTL != ttl {
					original := *s.Want
					original.TTL = ttl
					s.Want = &original
					s.Reason = "apply membership change at current RRset TTL before adjusting TTL"
				}
			}
			moving = true
		}
		for _, n := range updates {
			s := &r.Steps[n]
			switch {
			case manual:
				s.Action, s.Reason = "conflict", "cannot change TTL of "+key+" with unmanaged members"
			case moving:
				s.Action, s.Reason = "wait", "waiting for stable RRset membership before TTL change"
			case len(updates) != count:
				s.Action, s.Reason = "conflict", "incomplete RRset TTL authorization for "+key
			case count > 1:
				s.RRset = key
			}
		}
	}
}
