// Package plan computes publication actions without performing I/O.
package plan

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
)

type Item struct {
	Intent
	// DNS replacements that must finish before this SNI can be removed.
	Replacements    []Reference `json:",omitempty"`
	Slot            int
	Want            *pub.Value
	RemoteID, Proof string
	Last            pub.Result
	Action          string
	Observed        pub.View
	ObservedAt      time.Time
	Confirmed       *pub.Value `json:",omitempty"`
	PendingWrite    *Mutation  `json:",omitempty"`
	Absent          bool       `json:",omitempty"`
	Attempt         string     `json:",omitempty"`
}

func Group(target, host string) string { return target + "/" + host }
func (i Item) Key() string {
	return Group(i.Target, i.Host) + "/" + i.Type + "/" + strconv.Itoa(i.Slot)
}
func (i Item) Confirmation() string {
	data, _ := json.Marshal(i)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

type Step struct {
	CNAMEChecks []string `json:"-"`
	Alternative bool     `json:",omitempty"`
	Item
	Action, Reason, MemberID string
	Seen                     pub.View
	Scope                    string `json:",omitempty"`
	RRset                    string `json:",omitempty"`
	GroupToken               string `json:"-"`
	PolicyDigest             string `json:",omitempty"`
}
type Receipt struct {
	Step, Action string
	Result       pub.Result
}
type Report struct {
	Receipt   *Receipt        `json:",omitempty"`
	Recovered map[string]Item `json:"-"`
	Steps     []Step
	Issues    []string
}
type Association struct {
	Source string
	p.Ref
}
type Input struct {
	Scopes          map[string]string
	Platform        Platform
	Claims          []Claim
	Inventory       map[string]Item
	Owners          map[string]string
	Transfers       map[string]string
	Views           map[string]pub.View
	Errors          map[string]string
	Waiting         map[Association]bool
	PendingBackends map[Association]string
}

func entranceKey(gateway, listener, host string) string { return gateway + "/" + listener + "/" + host }
func Logical(c Claim) string                            { return c.Reference("").Entrance(c.Host) }
func (r Reference) Entrance(host string) string {
	if r.EntranceID != "" {
		return r.EntranceID + "/" + host
	}
	return entranceKey(r.Gateway, r.Listener, host)
}

func disagreement(a, b Intent) string {
	var fields []string
	if len(a.Refs) > 0 && len(b.Refs) > 0 && (a.Refs[0].RequireBackend != b.Refs[0].RequireBackend || a.Refs[0].InheritRoute != b.Refs[0].InheritRoute) {
		fields = append(fields, "different CNAME prerequisites")
	}
	if a.Mode != b.Mode {
		fields = append(fields, fmt.Sprintf("mode %s / %s", a.Mode, b.Mode))
	}
	if a.DependsOn != b.DependsOn {
		fields = append(fields, fmt.Sprintf("dependency %q / %q", a.DependsOn, b.DependsOn))
	}
	first, second := a.Values[0], b.Values[0]
	if first.TTL != second.TTL {
		fields = append(fields, fmt.Sprintf("TTL %d / %d", first.TTL, second.TTL))
	}
	if first.Proxied != second.Proxied {
		fields = append(fields, fmt.Sprintf("proxied %t / %t", first.Proxied, second.Proxied))
	}
	if !slices.EqualFunc(a.Values, b.Values, func(x, y pub.Value) bool { return x.Data == y.Data }) {
		fields = append(fields, fmt.Sprintf("record values %v / %v", a.Values, b.Values))
	}
	return strings.Join(fields, ", ")
}
func Build(in Input) Report {
	var report Report
	in.Views = maps.Clone(in.Views)
	recoverMarkers(&in, &report)
	auth := authorize(in, &report)
	held, blocked, waitingGroups := auth.held, auth.blocked, auth.waiting
	resolved, competing, ownerRefs := auth.resolved, auth.competing, auth.ownerRefs
	groups, conflict := mergeIntents(resolved, competing)
	expected := matchMembers(in, groups, conflict, held)
	for k, old := range in.Inventory {
		for _, r := range old.Refs {
			if competing[r.Entrance(old.Host)] {
				held[k] = "competing sources for logical entrance"
			}
		}
		if _, ok := expected[k]; !ok {
			old.Want = nil
			// Old databases may have the explicit owner but still carry its
			// predecessor's references. Never clean under the superseded policy.
			var refs []Reference
			for _, r := range old.Refs {
				entry := r.Entrance(old.Host)
				if owner := in.Owners[entry]; owner != "" && r.Source != owner {
					if len(ownerRefs[entry]) == 0 {
						held[k] = "current owner's cleanup authority unavailable"
						refs = append(refs, r)
						continue
					}
					for _, current := range ownerRefs[entry] {
						if !slices.Contains(refs, current) {
							refs = append(refs, current)
						}
					}
				} else {
					refs = append(refs, r)
				}
			}
			old.Refs = refs
			mode := ""
			for _, r := range old.Refs {
				policy := r.Policy
				if pol, ok := in.Platform.Policies[policy]; ok {
					if mode != "" && mode != pol.Mode {
						held[k] = "conflicting cleanup modes"
					}
					mode = pol.Mode
					old.Mode = mode
				} else {
					held[k] = "policy missing without retirement"
				}
			}
			expected[k] = old
		}
	}
	// A CNAME migration is authorized at name scope before the first delete.
	known := map[string]bool{}
	creating := map[string]string{}
	for _, i := range in.Inventory {
		g := Group(i.Target, i.Host)
		if i.Type == "CNAME" && i.pendingCreate() {
			creating[g] = i.Key()
		}
		if i.unsettledAlias(in.Views[g]) {
			waitingGroups[g] = "CNAME mutation awaiting terminal observation"
		}
		if i.RemoteID != "" {
			known[g+"/"+i.RemoteID] = true
		}
		if i.Proof != "" && i.RemoteID == "" {
			for _, m := range in.Views[g].Members {
				if m.Proof == i.Proof {
					known[g+"/"+m.ID] = true
				}
			}
		}
	}
	type kinds struct{ alias, other bool }
	desiredKinds := map[string]kinds{}
	for _, i := range groups {
		name := Group(i.Target, i.Host)
		k := desiredKinds[name]
		if i.Type == "CNAME" {
			k.alias = true
		} else {
			k.other = true
		}
		desiredKinds[name] = k
	}
	for _, k := range slices.Sorted(maps.Keys(expected)) {
		i := expected[k]
		g := Group(i.Target, i.Host)
		if why := held[k]; why != "" {
			blocked[g] = why
		}
		if i.Want == nil {
			continue
		}
		for _, m := range in.Views[g].Members {
			if incompatible(i.Type, m.Type) && !known[g+"/"+m.ID] {
				blocked[g] = "incompatible unmanaged record"
			}
		}
		if k := desiredKinds[g]; k.alias && k.other {
			blocked[g] = "incompatible desired record types"
		}
	}
	for _, k := range slices.Sorted(maps.Keys(expected)) {
		i := expected[k]
		g := Group(i.Target, i.Host)
		view, ok := in.Views[g]
		markers := in.Platform.Targets[i.Target].Type == "rfc2136"
		s := Step{Item: i, Seen: view, PolicyDigest: in.Scopes[i.Target]}
		if markers {
			s.Scope = in.Scopes[i.Target]
			options := map[string]Options{}
			for _, ref := range i.Refs {
				options[ref.Policy] = Merge(in.Platform.Targets[i.Target].Defaults, in.Platform.Policies[ref.Policy].Targets[i.Target])
			}
			raw, err := json.Marshal(options)
			if err != nil {
				blocked[g] = "cannot encode DNS policy: " + err.Error()
			}
			s.PolicyDigest = fmt.Sprintf("%x", sha256.Sum256(raw))
		}
		settlement := in.Inventory[k].settlement(view)
		switch {
		case in.Errors[g] != "":
			s.Action, s.Reason = "wait", in.Errors[g]
		case !ok:
			s.Action, s.Reason = "wait", "missing observation"
		case blocked[g] != "":
			s.Action, s.Reason = "conflict", blocked[g]
		case creating[g] != "" && creating[g] != k:
			s.Action, s.Reason = "wait", "CNAME create awaiting ownership proof"
		case in.Scopes[i.Target] != "" && settlement != "":
			s.Action, s.Mode, s.Scope = settlement, "manual", in.Scopes[i.Target]
			s.Reason = "verify the previous CNAME write has terminated before settling its observed result"
		case waitingGroups[g] != "":
			s.Action, s.Reason = "wait", waitingGroups[g]
		case view.Conflict != "":
			s.Action, s.Reason = "conflict", view.Conflict
		case markers:
			classifyMarker(&s, known, g)
		default:
			classify(&s, known, g)
		}

		if previous := in.Inventory[k]; previous.pendingCreate() && previous.Last.Status == pub.Written && (s.Action == "create" || s.Action == "adopt" || s.Action == "forget") {
			s.Action = "wait"
			s.Reason = "accepted create awaiting readback"
		}
		if previous := in.Inventory[k]; previous.UnprovenCreate() && (s.Action == "adopt" || s.Action != "conflict" && s.Action != "wait" && s.MemberID == "") {
			s.Action = "wait"
			s.Reason = "create unverified; ownership proof required"
			if previous.Confirmed == nil && i.Want == nil && !view.Pending && len(view.Members) <= 1 && (len(view.Members) == 0 || view.Members[0].Proof == "" && view.Members[0].ID != "" && view.Members[0].Type == i.Type) && withdrawn(in, previous) {
				s.Action = "resolve-unowned"
				s.Reason = "verify remote request has terminated before releasing local reservation"
				s.Scope = in.Scopes[i.Target]
			}
		}
		if !markers && s.Action == "create" && (s.Type == "A" || s.Type == "AAAA") {
			report.Steps = append(report.Steps, s)
			for _, m := range view.Members {
				if m.Type == s.Type && !known[g+"/"+m.ID] && !slices.ContainsFunc(i.Values, func(v pub.Value) bool { return sameData(v, m.Value) }) {
					choice := s
					choice.Action = "adopt"
					choice.Reason = "optional adoption of a different address"
					choice.MemberID = m.ID
					choice.Alternative = true
					report.Steps = append(report.Steps, choice)
				}
			}
		} else if s.Action == "adopt" && s.MemberID == "" && s.Want != nil {
			for _, m := range view.Members {
				if m.Type == s.Type && !known[g+"/"+m.ID] {
					candidate := s
					candidate.MemberID = m.ID
					report.Steps = append(report.Steps, candidate)
				}
			}
		} else {
			report.Steps = append(report.Steps, s)
		}
	}
	protectMarkers(&report, in.Platform)
	planTTL(&report, in.Platform)
	protectAliases(in, &report)
	slices.Sort(report.Issues)
	return report
}
func incompatible(a, b string) bool { return a != b && (a == "CNAME" || b == "CNAME") }
func classify(s *Step, known map[string]bool, g string) {
	var member *pub.Member
	var manual []pub.Member
	otherType := false
	for _, m := range s.Seen.Members {
		if s.RemoteID != "" && m.ID == s.RemoteID || s.RemoteID == "" && s.Proof != "" && m.Proof == s.Proof {
			if member != nil {
				s.Action, s.Reason = "conflict", "duplicate ownership evidence"
				return
			}
			member = &m
			continue
		}
		if incompatible(m.Type, s.Type) {
			otherType = true
		}
		if m.Type == s.Type && !known[g+"/"+m.ID] {
			manual = append(manual, m)
		}
	}
	if member != nil {
		s.MemberID = member.ID
		if member.Type != s.Type || s.Proof != "" && member.Proof != "" && s.Proof != member.Proof {
			s.Action, s.Reason = "conflict", "record identity changed type"
			return
		}
		if s.Want == nil {
			if s.Seen.Pending && s.UnprovenCreate() {
				s.Action = "verify"
				s.Reason = "awaiting stable observation"
				return
			}
			s.Action = "delete"
			return
		}
		if member.Value != *s.Want {
			s.Action = "update"
			return
		}
		if s.Seen.Pending {
			s.Action = "verify"
			return
		}
		s.Action = "none"
		return
	}
	if (s.Type == "A" || s.Type == "AAAA") && s.Want != nil && !otherType {
		for _, m := range manual {
			if sameData(m.Value, *s.Want) {
				s.Action = "adopt"
				s.MemberID = m.ID
				s.Reason = "matching address requires adoption"
				return
			}
		}
		s.Action = "create"
		return
	}
	if len(manual) > 0 {
		for _, m := range manual {
			if s.RemoteID == "" || s.Want != nil {
				s.Action, s.Reason = "adopt", "observed object has no proven ownership"
				if len(manual) == 1 {
					s.MemberID = m.ID
				}
				return
			}
		}
	}
	if s.Want == nil {
		if s.Seen.Pending {
			s.Action = "verify"
			return
		}
		s.Action = "forget"
		return
	}
	if otherType {
		s.Action, s.Reason = "wait", "awaiting removal of incompatible type"
		return
	}
	s.Action = "create"
}

func (i Item) pendingCreate() bool {
	return i.Action == "create" && i.Attempt != "" && (i.Last.Status == pub.Unknown || i.Last.Status == pub.Written)
}
func (i Item) UnprovenCreate() bool {
	// Confirmed can describe a previous incarnation lost to drift.
	return i.Action == "create" && i.Attempt != "" && i.RemoteID == "" && i.Proof != "" && i.Last.Status == pub.Unknown
}
func withdrawn(in Input, item Item) bool {
	if len(item.Refs) == 0 {
		return false
	}
	for _, r := range item.Refs {
		for _, c := range in.Claims {
			if c.Source == r.Source && c.Object == r.Object && c.Parent == r.Parent && c.Host == item.Host {
				return false
			}
		}
	}
	return true
}

type resolvedClaim struct {
	entry   string
	intents []Intent
}

type authorization struct {
	resolved               []resolvedClaim
	held, blocked, waiting map[string]string
	competing              map[string]bool
	ownerRefs              map[string][]Reference
}

func authorize(in Input, report *Report) authorization {

	held := map[string]string{}
	blocked := map[string]string{}
	waitingGroups := map[string]string{}

	claims := slices.Clone(in.Claims)
	slices.SortFunc(claims, func(a, b Claim) int {
		return slices.Compare([]string{a.Source, a.Object, a.Parent, a.Host}, []string{b.Source, b.Object, b.Parent, b.Host})
	})
	hold := func(c Claim, why string, pending bool) {
		report.Issues = append(report.Issues, fmt.Sprintf("%s %s %s: %s", c.Source, c.Object, c.Host, why))
		for k, i := range in.Inventory {
			for _, r := range i.Refs {
				// Existing databases can contain references from before the
				// transfer and inventory updates were made atomic.
				transferred := in.Owners[Logical(c)] == c.Source && r.Entrance(i.Host) == Logical(c) && r.Source != c.Source
				same := r.Source == c.Source && r.Object == c.Object && r.Parent == c.Parent && i.Host == c.Host
				if !transferred && (!same || in.Platform.Policies[r.Policy].Retired) {
					continue
				}
				if pending {
					waitingGroups[Group(i.Target, i.Host)] = why
				} else {
					held[k] = why
				}
			}
		}
	}

	var resolved []resolvedClaim
	sources := map[string]string{}
	competing := map[string]bool{}
	ownerRefs := map[string][]Reference{}
	for _, c := range claims {
		entry := Logical(c)
		owner := in.Owners[entry]
		if owner != "" && owner != c.Source && in.Transfers[entry] != "" {
			report.Issues = append(report.Issues, fmt.Sprintf("%s %s ignored after transfer to %s", c.Source, Logical(c), owner))
			continue
		}
		name, e := in.Platform.Select(c)
		if e != nil {
			hold(c, e.Error(), false)
			continue
		}
		association := Association{c.Source, c.Ref}

		pending := in.PendingBackends[association]
		var intents []Intent
		if pending == "" || c.InheritRoute {
			intents, e = in.Platform.ResolveTargets(c, name, func(target string, err error) {
				// Missing intents for an invalid DNS owner are not withdrawals.
				// Hold all records for that owner, including other references.
				blocked[Group(target, c.Host)] = err.Error()
				report.Issues = append(report.Issues, fmt.Sprintf("%s %s %s target %s: %v", c.Source, c.Object, c.Host, target, err))
			})
			if e != nil {
				hold(c, e.Error(), false)
				continue
			}

		}
		// A policy cannot write a parent-zone copy below a delegated child.
		// Hold the affected view and its entrance while preserving other views.
		if c.CNAME != "" {
			for _, i := range intents {
				if i.Type != "CNAME" || in.Platform.DirectDNS(i.Target, i.Host) == i.Target {
					continue
				}
				why := "alias requires most specific authoritative zone for " + i.Host + " on " + i.Target
				waitingGroups[Group(i.Target, i.Host)] = why
				if i.DependsOn != "" {
					waitingGroups[Group(i.DependsOn, i.Host)] = why
				}
			}
		}
		if owner == c.Source {
			ownerRefs[entry] = append(ownerRefs[entry], in.Platform.Reference(c, name))
		}
		if in.Platform.Policies[name].Retired || len(in.Platform.Policies[name].Targets) == 0 {
			continue
		}
		if previous, ok := sources[entry]; (ok && previous != c.Source) || (owner != "" && owner != c.Source) {
			report.Issues = append(report.Issues, fmt.Sprintf("%s competing sources %s %s %s", entry, owner, previous, c.Source))
			competing[entry] = true
		}
		sources[entry] = c.Source
		if in.Waiting[association] {
			hold(c, "source association awaiting confirmation", false)
			continue
		}
		if pending != "" {
			hold(c, pending, true)
			if c.InheritRoute {
				// Keep admitted prerequisites visible to shared names even before a
				// route is available. No placeholder forwarding address is published.
				for _, i := range intents {
					waitingGroups[Group(i.Target, i.Host)] = pending
					if i.Type == "CNAME" {
						resolved = append(resolved, resolvedClaim{entry: entry, intents: []Intent{i}})
					}
				}
			}
			continue
		}
		resolved = append(resolved, resolvedClaim{entry: entry, intents: intents})
	}

	return authorization{resolved: resolved, held: held, blocked: blocked, waiting: waitingGroups, competing: competing, ownerRefs: ownerRefs}
}

// CurrentReferences uses the same authorization and conflict rules as Build.
// A verified shared member can gain or lose references even if no reconciliation
// runs between two snapshots. Never reassign an unresolved operation.
func CurrentReferences(in Input) map[string][]Reference {
	auth := authorize(in, &Report{})
	groups, conflicts := mergeIntents(auth.resolved, auth.competing)
	out := map[string][]Reference{}
	for key, item := range in.Inventory {
		if item.Confirmed == nil || item.PendingWrite != nil || item.pendingCreate() {
			continue
		}
		group := Group(item.Target, item.Host)
		kind := group + "/" + item.Type
		if auth.held[key] != "" || auth.blocked[group] != "" || auth.waiting[group] != "" || conflicts[kind] != "" {
			continue
		}
		if slices.ContainsFunc(item.Refs, func(r Reference) bool { return auth.competing[r.Entrance(item.Host)] }) {
			continue
		}
		intent, ok := groups[kind]
		// An unexecuted change of value carries the current cleanup authority.
		// Confirmed, ID and proof remain the old member's evidence.
		if !ok {
			continue
		}
		out[key] = intent.Refs
	}
	return out
}

func mergeIntents(resolved []resolvedClaim, competing map[string]bool) (map[string]Intent, map[string]string) {
	groups := map[string]Intent{}
	conflict := map[string]string{}
	for _, c := range resolved {
		for _, v := range c.intents {
			k := Group(v.Target, v.Host) + "/" + v.Type
			if competing[c.entry] {
				conflict[k] = "competing sources for logical entrance"
			}
			if old, ok := groups[k]; ok {
				if why := disagreement(old, v); why != "" {
					conflict[k] = why
				}
				old.Refs = append(old.Refs, v.Refs...)
				groups[k] = old
			} else {
				groups[k] = v
			}
		}
	}

	return groups, conflict
}
func matchMembers(in Input, groups map[string]Intent, conflict, held map[string]string) map[string]Item {
	expected := map[string]Item{}
	for k, v := range groups {
		slices.SortFunc(v.Refs, func(a, b Reference) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
		var slots []int
		if in.Platform.Targets[v.Target].Type == "rfc2136" || v.Type == "A" || v.Type == "AAAA" {
			slots = memberSlots(in, v)
		}
		for pos := range v.Values {
			i := Item{Intent: v, Slot: pos, Want: &v.Values[pos]}
			if slots != nil {
				i.Slot = slots[pos]
			}
			old := in.Inventory[i.Key()]
			i.Replacements = old.Replacements
			i.Confirmed, i.PendingWrite, i.Absent = old.Confirmed, old.PendingWrite, old.Absent
			i.Attempt = old.Attempt
			i.Action = old.Action
			i.RemoteID, i.Proof = old.RemoteID, old.Proof
			i.Last = old.Last
			i.Observed, i.ObservedAt = old.Observed, old.ObservedAt
			expected[i.Key()] = i
			if conflict[k] != "" {
				held[i.Key()] = conflict[k]
			}
		}
	}

	return expected
}
