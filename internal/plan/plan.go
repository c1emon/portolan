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
	Slot            int
	Want            *pub.Value
	RemoteID, Proof string
	Last            pub.Result
	Action          string
	Observed        pub.View
	ObservedAt      time.Time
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
	Item
	Action, Reason, MemberID string
	Seen                     pub.View
}
type Report struct {
	Steps  []Step
	Issues []string
}
type Association struct {
	Source string
	p.Ref
}
type Input struct {
	Platform  Platform
	Claims    []Claim
	Inventory map[string]Item
	Owners    map[string]string
	Views     map[string]pub.View
	Errors    map[string]string
	Waiting   map[Association]bool
}

func Logical(c Claim) string { return c.Gateway + "/" + c.Listener + "/" + c.Host }

func disagreement(a, b Intent) string {
	var fields []string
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
	expected := map[string]Item{}
	held := map[string]string{}
	groups := map[string]Intent{}
	currentPolicies := map[Association]string{}
	conflict := map[string]string{}
	claims := slices.Clone(in.Claims)
	slices.SortFunc(claims, func(a, b Claim) int {
		return slices.Compare([]string{a.Source, a.Object, a.Parent, a.Host}, []string{b.Source, b.Object, b.Parent, b.Host})
	})
	owners := map[string]string{}
	competing := map[string]bool{}
	for _, c := range claims {
		key := Logical(c)
		if prev := owners[key]; prev != "" && prev != c.Source {
			competing[key] = true
		}
		owners[key] = c.Source
	}
	hold := func(c Claim, why string) {
		report.Issues = append(report.Issues, fmt.Sprintf("%s %s %s: %s", c.Source, c.Object, c.Host, why))
		for k, i := range in.Inventory {
			for _, r := range i.Refs {
				if r.Source == c.Source && r.Object == c.Object && r.Parent == c.Parent && i.Host == c.Host {
					if pol, ok := in.Platform.Policies[r.Policy]; !ok || !pol.Retired {
						held[k] = why
					}
				}
			}
		}
	}
	for _, c := range claims {
		owner := in.Owners[Logical(c)]
		if owner != "" && owner != c.Source {
			report.Issues = append(report.Issues, fmt.Sprintf("%s %s ignored after transfer to %s", c.Source, Logical(c), owner))
			continue
		}
		if in.Waiting[Association{c.Source, c.Ref}] {
			hold(c, "source association awaiting confirmation")
			continue
		}
		name, e := in.Platform.Select(c)
		if e != nil {
			hold(c, e.Error())
			continue
		}
		currentPolicies[Association{c.Source, c.Ref}] = name
		intents, e := in.Platform.Resolve(c, name)
		if e != nil {
			hold(c, e.Error())
			continue
		}
		for _, v := range intents {
			k := Group(v.Target, v.Host) + "/" + v.Type
			if competing[Logical(c)] && owner == "" {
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
	for k, v := range groups {
		slices.SortFunc(v.Refs, func(a, b Reference) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
		for pos := range v.Values {
			i := Item{Intent: v, Slot: pos, Want: &v.Values[pos]}
			old := in.Inventory[i.Key()]
			i.RemoteID, i.Proof = old.RemoteID, old.Proof
			i.Last = old.Last
			i.Observed, i.ObservedAt = old.Observed, old.ObservedAt
			expected[i.Key()] = i
			if conflict[k] != "" {
				held[i.Key()] = conflict[k]
			}
		}
	}
	for k, old := range in.Inventory {
		if _, ok := expected[k]; !ok {
			old.Want = nil
			mode := ""
			for _, r := range old.Refs {
				policy := r.Policy
				if current, ok := currentPolicies[Association{r.Source, p.Ref{Object: r.Object, Parent: r.Parent, Host: old.Host}}]; ok {
					policy = current
				}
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
	for _, i := range in.Inventory {
		g := Group(i.Target, i.Host)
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
	blocked := map[string]string{}
	for k, i := range expected {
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
		s := Step{Item: i, Seen: view}
		switch {
		case in.Errors[g] != "":
			s.Action, s.Reason = "wait", in.Errors[g]
		case !ok:
			s.Action, s.Reason = "wait", "missing observation"
		case blocked[g] != "":
			s.Action, s.Reason = "conflict", blocked[g]
		case view.Conflict != "":
			s.Action, s.Reason = "conflict", view.Conflict
		default:
			classify(&s, known, g)
		}
		if s.Action == "adopt" && s.MemberID == "" && s.Want != nil {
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
		if member.ManualOnly {
			s.Action, s.Reason = "conflict", "object belongs to manual configuration"
			return
		}
		if s.Want == nil {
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
