package docker

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/c1emon/portolan/internal/agent"
	p "github.com/c1emon/portolan/internal/publication"
	"github.com/c1emon/portolan/internal/store"
)

var ErrState = errors.New("invalid or unavailable docker checkpoint, reporting halted")

// Pending is the baseline that may have reached the controller. A rejected
// candidate keeps its version reserved without replacing Active.
type checkpoint struct {
	Format   int
	Active   State
	Pending  *State
	Attempt  p.Snapshot
	Rejected bool
	// A rejected attempt reserves its version but cannot describe the
	// surviving baseline. Keep the latter's unversioned projection separately.
	RejectedBaseline *rejectedBaseline `json:",omitempty"`
}

type rejectedBaseline struct {
	Snapshot p.Snapshot
	// Ready can include a declaration whose only attempt was rejected.
	// Its presence alone cannot reconstruct potentially delivered references.
	History map[string]bool
}

func validState(s State) bool {
	if s.Engine == "" || strings.TrimSpace(s.Engine) != s.Engine || s.History == nil || s.Services == nil {
		return false
	}
	for h, ok := range s.History {
		if !ok || !p.Host(h) {
			return false
		}
	}
	for id, v := range s.Services {
		kind, name, ok := strings.Cut(id, ":")
		switch kind {
		case "id", "name":
			if !ok || !identifier.MatchString(name) {
				return false
			}
		case "compose":
			project, service, _ := strings.Cut(name, ":")
			if !identifier.MatchString(project) || !identifier.MatchString(service) {
				return false
			}
		default:
			return false
		}
		if len(v.Hosts) == 0 || v.Elapsed < 0 || v.Elapsed != 0 && v.Reason != "grace" || !slices.IsSorted(v.Hosts) {
			return false
		}
		if v.Backend != "" && !p.Host(v.Backend) || v.Policy != "" && !p.Host(v.Policy) {
			return false
		}
		for i, h := range v.Hosts {
			if !p.Host(h) || i > 0 && h == v.Hosts[i-1] {
				return false
			}
		}
	}
	return true
}

func HasCheckpoint(db store.DB) (bool, error) {
	if db.DB == nil {
		return false, ErrState
	}
	var raw json.RawMessage
	if err := db.Load("providerState", &raw); err != nil {
		return false, ErrState
	}
	return raw != nil, nil
}

// Open reads only durable data. A restart deliberately has no monotonic timestamp.
func Open(rep agent.Reporter, source string) (State, error) {
	exists, err := HasCheckpoint(rep.DB)
	if err != nil {
		return State{}, err
	}
	st, err := rep.State(source)
	if err != nil {
		return State{}, ErrState
	}
	if !exists && st.Attempted == 0 {
		var raw json.RawMessage
		if rep.DB.Load("snapshot", &raw) != nil || raw != nil {
			return State{}, ErrState
		}
		return State{Source: source}, nil
	}
	var c checkpoint
	var snap p.Snapshot
	if rep.DB.Load("providerState", &c) != nil || rep.DB.Load("snapshot", &snap) != nil || c.Format != 1 || st.Attempted == 0 || !reflect.DeepEqual(c.Attempt, snap) || c.Active.Source != source || !validState(c.Active) {
		return State{}, ErrState
	}
	base := c.Active
	if c.Pending != nil {
		if c.Rejected || !validState(*c.Pending) || c.Pending.Engine != base.Engine || c.Pending.Source != source {
			return State{}, ErrState
		}
		base = *c.Pending
	}
	expected, _ := base.Snapshot()
	if c.Rejected {
		if c.RejectedBaseline == nil || !reflect.DeepEqual(expected, c.RejectedBaseline.Snapshot) ||
			!reflect.DeepEqual(base.History, c.RejectedBaseline.History) {
			return State{}, ErrState
		}
	} else {
		if c.RejectedBaseline != nil {
			return State{}, ErrState
		}
		expected.Version = st.Attempted
		if !reflect.DeepEqual(expected, snap) {
			return State{}, ErrState
		}
		for _, d := range snap.Ready {
			if !base.History[d.Host] {
				return State{}, ErrState
			}
		}
		// A crash can occur between recording the 204 and pruning history.
		if st.Confirmed == st.Attempted {
			base.History = references(snap)
		}
	}
	return base, nil
}

func references(snapshot p.Snapshot) map[string]bool {
	refs := map[string]bool{}
	for _, d := range snapshot.Ready {
		refs[d.Host] = true
	}
	for _, w := range snapshot.Waiting {
		refs[w.Host] = true
	}
	return refs
}

type Session struct {
	Base State
	Last time.Time
}

// Commit is called only by the supervisor. Any failure to make a handoff
// decision durable is fatal: no writer may resume from an older baseline.
func (s *Session) Commit(ctx context.Context, r *Reader, rep agent.Reporter, o Observation, now time.Time, candidate bool) ([]string, error) {
	var elapsed time.Duration
	if !candidate && !s.Last.IsZero() {
		elapsed = now.Sub(s.Last)
	}
	next, issues, err := r.Advance(s.Base, o, elapsed)
	if err != nil {
		if !candidate {
			s.Last = time.Time{}
		}
		return nil, err
	}
	snapshot, conflicts := next.Snapshot()
	issues = append(issues, conflicts...)
	if ctx.Err() != nil {
		return issues, ctx.Err()
	}
	for _, d := range snapshot.Ready {
		next.History[d.Host] = true
	}
	c := checkpoint{Format: 1, Active: next}
	if candidate {
		c.Active = s.Base
		c.Pending = &next
	}
	version, err := rep.ReportWithState(ctx, snapshot, func(saved p.Snapshot) any { c.Attempt = saved; return c })
	if version == 0 {
		return issues, ErrState
	}
	c.Pending = nil
	switch {
	case errors.Is(err, agent.ErrNotAccepted):
		c.Rejected = true
		if !candidate {
			next.History = s.Base.History
			if next.History == nil {
				next.History = map[string]bool{}
			}
			c.Active = next
		}
		baseline, _ := c.Active.Snapshot()
		c.RejectedBaseline = &rejectedBaseline{Snapshot: baseline, History: c.Active.History}
	case err == nil || errors.Is(err, agent.ErrConfirmationPersistence):
		next.History = references(snapshot)
		c.Active = next
	default:
		c.Active = next
	}
	if rep.DB.Save("providerState", c) != nil {
		return issues, ErrState
	}
	if !candidate || !c.Rejected {
		s.Base = c.Active
		s.Last = now
	}
	return issues, err
}
