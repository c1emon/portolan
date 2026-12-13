package controller

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
)

// Status is an allowlist. Never serialize a report, snapshot, credential,
// raw adapter error or approval token from these endpoints.
type Status struct {
	Section  string
	Overview *Overview       `json:",omitempty"`
	Sources  *[]SourceStatus `json:",omitempty"`
	Targets  *[]TargetStatus `json:",omitempty"`
	Failures *[]Failure      `json:",omitempty"`
}
type Overview struct {
	LastReconcile                           *time.Time
	Result                                  string
	Pending, AwaitingConfirmation, Problems int
}
type SourceStatus struct {
	Source      string
	Version     uint64
	LastContact *time.Time
	Waiting     int
}
type TargetStatus struct {
	Target              string
	LastObservation     *time.Time
	ConsecutiveFailures int
	State               string
}
type Failure struct {
	Target, Object, Owner, Backend, Stage string
	Outcome                               pub.Outcome
	Reason                                string
	Recovery                              pub.Recovery
	Count                                 int
	ObservedAt                            *time.Time
	NextRetry                             *time.Time
}

func timestamp(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}
func problem(s plan.Step) Failure {
	f := Failure{Target: s.Target, Object: s.Key(), Stage: "plan", Reason: "waiting for current input", Recovery: pub.Review}
	if len(s.Refs) > 0 {
		f.Owner = s.Refs[0].Source
		f.Backend = s.Refs[0].Backend
	}
	switch {
	case s.Action == "conflict" && s.Reason == plan.ErrDomainDenied.Error():
		// A blocked shared step may list only the still-authorized source.
		// The per-claim failure identifies the actual denied source.
		f.Reason = plan.ErrDomainDenied.Error()
		f.Owner, f.Backend = "", ""
	case s.Action == "conflict":
		f.Reason = "resolve ownership or configuration conflict"
	case s.Action == "adopt" || s.Action == "resolve-unowned" || s.Mode == "manual" && executable(s.Action):
		f.Reason = "administrator confirmation required"
	case s.DependsOn != "":
		f.Reason = "verify entrance dependency"
	}
	return f
}

// ConfigRejected reports a failure before an adapter candidate was built.
// No parser error, credential reference or candidate content is retained.
func (c *Engine) ConfigRejected(rejected bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.candidate = nil
	if rejected {
		c.candidate = &faultKey{}
	}
}

// Called under mu with a complete report, never a worker's partial view.
func (c *Engine) remember(r plan.Report) {
	c.trackResolutionHints(r)
	c.awaiting = map[string]bool{}
	c.summary = Overview{LastReconcile: timestamp(c.health.now().UTC()), Result: "completed"}
	live := map[faultKey]bool{}
	c.problems = map[string]Failure{}
	for _, s := range r.Steps {
		live[keyFor(s.Target, s.Host, "read", c.adapters[s.Target])] = true
		live[c.writeKey(s)] = true
		if s.Action == "none" {
			continue
		}
		f := problem(s)
		if s.Last.Recovery == pub.Permission || dependencies(s, r) && (s.Action == "adopt" || s.Action == "resolve-unowned" || executable(s.Action) && s.Mode == "manual") {
			c.awaiting[s.Key()] = true
		}
		c.problems[s.Key()] = f
	}
	c.summary.AwaitingConfirmation = len(c.awaiting)
	// A withdrawal can leave no step that could ever report recovery.
	c.health.Lock()
	for k := range c.health.faults {
		if (k.stage == "write" || k.stage == "read") && !live[k] && !c.busy[c.state.Scopes[k.target]] {
			delete(c.health.faults, k)
		}
	}
	c.health.Unlock()
	if len(r.Issues) > 0 {
		in := c.planningInput()
		for _, cl := range in.Claims {
			b, err := c.platform.BindingFor(cl)
			key := "claim/" + grantKey(cl.Source, cl.Ref)
			if err == nil && !b.AllowsDomain(cl.Host) {
				c.problems[key] = Failure{Owner: cl.Source, Object: cl.Host, Stage: "plan", Reason: plan.ErrDomainDenied.Error(), Recovery: pub.Review}
				continue
			}
			if in.PendingBackends[plan.Association{Source: cl.Source, Ref: cl.Ref}] == "" {
				continue
			}
			backend := cl.Backend
			if err == nil {
				backend, _ = b.SelectBackend(cl.Backend)
			}
			c.problems[key] = Failure{Owner: cl.Source, Backend: backend, Object: cl.Host, Stage: "plan", Reason: "check backend availability and authorization", Recovery: pub.Review}
		}
		if len(c.problems) == 0 {
			c.problems["plan"] = Failure{Stage: "plan", Reason: "review declaration, policy and ownership issues", Recovery: pub.Review}
		}
	}
	if len(c.problems) > 0 || len(r.Issues) > 0 {
		c.summary.Result = "unresolved"
	}
}

func (f *Failure) classify(status pub.Outcome, recovery pub.Recovery) {
	f.Outcome = status
	f.Recovery = recovery
	switch recovery {
	case pub.Permission:
		f.Reason = "repair write permission and confirm a new plan"
	case pub.Retry:
		f.Reason = "retry after backoff"
	case pub.Reobserve:
		f.Reason = "verify remote state and ownership"
	default:
		f.Reason = "review configuration and ownership"
		f.Recovery = pub.Review
	}
}

// Caller holds mu. Only local state is inspected, including during a write.
func (c *Engine) status(section string) Status {
	out := Status{Section: section}
	if section == "sources" {
		ids := map[string]bool{}
		for _, id := range c.tokens {
			if id != "@admin" {
				ids[id] = true
			}
		}
		for id := range c.state.Sources {
			ids[id] = true
		}
		rows := []SourceStatus{}
		for _, id := range slices.Sorted(maps.Keys(ids)) {
			s := c.state.Sources[id].Snapshot
			rows = append(rows, SourceStatus{id, s.Version, timestamp(c.contacts[id]), len(s.Waiting)})
		}
		out.Sources = &rows
		return out
	}
	summary := c.summary
	if summary.LastReconcile == nil {
		summary.Result = "unknown"
	}
	issues := map[string]Failure{}
	maps.Copy(issues, c.problems)
	for id, src := range c.state.Sources {
		for name, b := range src.Backends {
			if b.Reason != "" && backendAuthorized(c.platform, id, b) {
				issues["backend/"+id+"/"+name] = Failure{Owner: id, Backend: name, Stage: "source", Reason: "check backend report", Recovery: pub.Review}
			}
		}
		if len(src.Issues)+len(src.Snapshot.Waiting) > 0 {
			issues["source/"+id] = Failure{Owner: id, Stage: "source", Reason: "check rejected or waiting declarations", Recovery: pub.Review}
		}
	}
	for k, i := range c.state.Inventory {
		status := i.Last.Status
		if status == pub.Verified || status == "" {
			continue
		}
		recovery := i.Last.Recovery
		if status == pub.Unknown || status == pub.Written || i.PendingWrite != nil {
			summary.Pending++
			recovery = pub.Reobserve
		}
		f := problem(plan.Step{Item: i})
		f.Stage = "write"
		f.ObservedAt = timestamp(i.ObservedAt)
		f.classify(status, recovery)
		issues[k] = f
	}
	targets := []TargetStatus{}
	m := c.health
	m.Lock()
	defer m.Unlock()
	if k := c.candidate; k != nil {
		failure := Failure{Target: k.target, Stage: "configuration", Reason: "candidate rejected; check configuration", Recovery: pub.Review}
		if fault, ok := m.faults[*k]; ok {
			failure.Count = fault.Count
			failure.NextRetry = timestamp(fault.Next)
			failure.Recovery = fault.Recovery
			failure.Reason = "candidate identity unconfirmed; active configuration retained"
		}
		issues["configuration"] = failure
	}
	for _, id := range slices.Sorted(maps.Keys(c.platform.Targets)) {
		key := keyFor(id, "", "", c.connections[id])
		row := TargetStatus{Target: id, LastObservation: timestamp(m.observed[key]), State: "unknown"}
		if row.LastObservation != nil {
			row.State = "observed"
		}
		if c.adapters[id] == nil {
			row.State = "unavailable"
		}
		for k, v := range m.faults {
			if k.target != id || k.connection != key.connection {
				continue
			}
			row.ConsecutiveFailures = max(row.ConsecutiveFailures, v.Count)
			row.State = "failed"
			object := k.host
			if k.stage != "write" {
				object = id + "/" + k.stage + "/" + k.host
			}
			f := issues[object]
			f.Object = k.host
			f.Target = id
			f.Stage = k.stage
			f.Count = v.Count
			f.NextRetry = timestamp(v.Next)
			f.classify(v.Status, v.Recovery)
			if v.Cause != "" {
				f.Reason = v.Cause
			}
			issues[object] = f
		}
		if c.busy[c.state.Scopes[id]] {
			row.State = "in_flight"
		}
		targets = append(targets, row)
	}
	if section == "targets" {
		out.Targets = &targets
		return out
	}
	if section == "failures" {
		rows := slices.Collect(maps.Values(issues))
		if rows == nil {
			rows = []Failure{}
		}
		slices.SortFunc(rows, func(a, b Failure) int {
			return cmp.Or(strings.Compare(a.Target, b.Target), strings.Compare(a.Object, b.Object), strings.Compare(a.Stage, b.Stage), strings.Compare(a.Owner, b.Owner), strings.Compare(a.Backend, b.Backend))
		})
		out.Failures = &rows
		return out
	}
	summary.Problems = len(issues)
	out.Overview = &summary
	return out
}
