package publication

import (
	"encoding/json"
	"errors"
	"fmt"

	strict "sigs.k8s.io/json"
)

// Complete is used only for trusted, already parsed source documents.
func (s *Snapshot) Complete() {
	if s.Ready == nil {
		s.Ready = []Declaration{}
	}
	if s.Waiting == nil {
		s.Waiting = []Pending{}
	}
	if s.Backends == nil {
		s.Backends = []Backend{}
	}
}

// DecodeSnapshot accepts only source fields. Resolved fields are private to
// the controller even when their JSON value would decode to a zero value.
func DecodeSnapshot(raw []byte, s *Snapshot) error {
	var wire struct {
		Format       int
		Source, Path string
		Version      uint64
		Synced       bool
		Ready        []json.RawMessage
		Waiting      []Pending
		Backends     []Backend
	}
	if issues, err := strict.UnmarshalStrict(raw, &wire); err != nil || len(issues) != 0 {
		return errors.New("invalid snapshot fields")
	}
	if wire.Format != IndependentFormat {
		return errors.New("unsupported snapshot format")
	}
	if wire.Ready == nil {
		return errors.New("invalid Ready array")
	}
	if wire.Waiting == nil {
		return errors.New("invalid Waiting array")
	}
	if wire.Backends == nil {
		return errors.New("invalid Backends array")
	}
	next := Snapshot{Format: wire.Format, Source: wire.Source, Path: wire.Path, Version: wire.Version, Synced: wire.Synced, Ready: []Declaration{}, Waiting: wire.Waiting, Backends: wire.Backends}
	for index, data := range wire.Ready {
		var d struct {
			Ref
			Gateway, Listener, Policy, Backend string
		}
		if issues, err := strict.UnmarshalStrict(data, &d); err != nil || len(issues) != 0 || d.Object == "" {
			return fmt.Errorf("invalid Ready declaration at index %d", index)
		}
		next.Ready = append(next.Ready, Declaration{Ref: d.Ref, Gateway: d.Gateway, Listener: d.Listener, Policy: d.Policy, Backend: d.Backend})
	}
	*s = next
	return nil
}
