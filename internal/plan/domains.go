package plan

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	p "github.com/c1emon/portolan/internal/publication"
)

var ErrDomainDenied = errors.New("domain not authorized")

// Omission preserves legacy access. A present field must be an array,
// including after the controller clones a platform through JSON.
func (b *Binding) UnmarshalJSON(data []byte) error {
	type plain Binding
	var wire struct {
		plain
		Domains json.RawMessage `json:"allowedDomains"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return err
	}
	next := Binding(wire.plain)
	if wire.Domains != nil {
		if err := json.Unmarshal(wire.Domains, &next.AllowedDomains); err != nil || next.AllowedDomains == nil {
			return next.domainError("expected an array of strings")
		}
		if err := next.validateDomains(); err != nil {
			return err
		}
	}
	*b = next
	return nil
}

func (b Binding) domainError(reason string) error {
	return fmt.Errorf("binding %s/%s/%s allowedDomains: %s", b.Source, b.Gateway, b.Listener, reason)
}

func (b Binding) validateDomains() error {
	for i, rule := range b.AllowedDomains {
		if !p.Host(strings.TrimPrefix(rule, "*.")) {
			return b.domainError(fmt.Sprintf("invalid rule at index %d", i))
		}
	}
	return nil
}

func (b Binding) AllowsDomain(host string) bool {
	if b.AllowedDomains == nil {
		return true
	}
	if !p.Host(host) {
		return false
	}
	for _, rule := range b.AllowedDomains {
		if rule == host || strings.HasPrefix(rule, "*.") && strings.HasSuffix(host, rule[1:]) {
			return true
		}
	}
	return false
}
