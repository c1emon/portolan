package publication

import (
	"encoding/json"
	"errors"
	"fmt"

	strict "sigs.k8s.io/json"
)

func option(raw json.RawMessage, dst *bool) bool {
	return raw == nil || string(raw) != "null" && json.Unmarshal(raw, dst) == nil
}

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
			Gateway, Listener, Policy                    string
			Backend, CNAME, RequireBackend, InheritRoute json.RawMessage
		}
		if issues, err := strict.UnmarshalStrict(data, &d); err != nil || len(issues) != 0 || d.Object == "" {
			return fmt.Errorf("invalid Ready declaration at index %d", index)
		}
		decl := Declaration{Ref: d.Ref, Gateway: d.Gateway, Listener: d.Listener, Policy: d.Policy}
		if d.Backend != nil && json.Unmarshal(d.Backend, &decl.Backend) != nil {
			return fmt.Errorf("invalid Ready declaration at index %d", index)
		}
		if d.CNAME != nil || d.RequireBackend != nil || d.InheritRoute != nil {
			if d.Backend != nil || json.Unmarshal(d.CNAME, &decl.CNAME) != nil || decl.CNAME == "" ||
				!option(d.RequireBackend, &decl.RequireBackend) || !option(d.InheritRoute, &decl.InheritRoute) ||
				!decl.ValidAlias() {
				return fmt.Errorf("invalid Ready declaration at index %d", index)
			}
		}
		next.Ready = append(next.Ready, decl)
	}
	*s = next
	return nil
}
