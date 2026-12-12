package publisher

import (
	"context"
)

type Value struct {
	Type, Data string
	TTL        int
	Proxied    bool
}
type Member struct {
	ID, Proof string
	Value
}
type View struct {
	Members  []Member
	Revision string
	Pending  bool
	Conflict string
}
type Change struct {
	Host, ID, Proof string
	Before          View
	Want            *Value
	// Approved contains the authorized values for an RFC 2136 RRset update.
	Approved map[string]*Value
}
type Outcome string

const (
	Unknown  Outcome = "write unknown"
	Rejected Outcome = "not written"
	Written  Outcome = "written, verification pending"
	Verified Outcome = "verified"
	Conflict Outcome = "ownership conflict"
)

type Result struct {
	Status     Outcome
	ID, Reason string
}
type Adapter interface {
	Scope(context.Context) (string, error)
	Types() []string
	Read(context.Context, string) (View, error)
	Write(context.Context, Change) Result
}

// MarkerAdapter adopts a selected manual member by conditionally adding
// ownership evidence. The resulting member ID is the supplied Proof.
type MarkerAdapter interface {
	Adapter
	Adopt(context.Context, Change) Result
}

// Preparer performs all potentially blocking reads before authorization.
// The returned closure sends the prepared conditional mutation exactly once.
type Preparer interface {
	Prepare(context.Context, Change, bool) (func() Result, Result)
}
