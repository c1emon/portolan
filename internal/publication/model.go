// Package publication describes source snapshots independently of their provider.
package publication

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

type Ref struct{ Object, Parent, Host string }
type Declaration struct {
	Ref
	Gateway, Listener, Policy string
	Addresses                 []string
	Backend                   string `json:",omitempty"`
	Port                      int    `json:",omitempty"` // Resolved by the controller, never accepted from an agent.
	Path                      string `json:",omitempty"` // File path recorded in the source envelope.
	EntranceID                string `json:",omitempty"` // Derived from the authorized binding.
}
type Pending struct {
	Ref
	Reason string
}

const IndependentFormat = 2

type Backend struct {
	Name, Object    string
	Gateway, Reason string
	Addresses       []string
	Port            int
}

func (b Backend) Validate() error {
	if !Host(b.Name) || b.Object == "" {
		return errors.New("invalid backend identity")
	}
	if b.Port < 0 || b.Port > 65535 {
		return errors.New("invalid backend port")
	}
	if b.Reason != "" {
		if len(b.Addresses) != 0 || b.Port != 0 {
			return errors.New("pending backend carries ready data")
		}
		return nil
	}
	if len(b.Addresses) == 0 {
		return errors.New("backend has no addresses")
	}
	return validateAddresses(b.Addresses)
}

func validateAddresses(addresses []string) error {
	for _, v := range addresses {
		ip, err := netip.ParseAddr(v)
		if err != nil || ip.Zone() != "" {
			return errors.New("invalid backend IP")
		}
	}
	return nil
}

type Snapshot struct {
	Format   int       `json:",omitempty"`
	Backends []Backend `json:",omitempty"`
	Path     string    `json:",omitempty"`
	Source   string
	Version  uint64
	Synced   bool
	Ready    []Declaration
	Waiting  []Pending
}

var label = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")

// GatewayRef reports whether ref names a Kubernetes Gateway by namespace/name.
func GatewayRef(ref string) bool {
	ns, name, ok := strings.Cut(ref, "/")
	return ok && len(validation.IsDNS1123Label(ns)) == 0 && len(validation.IsDNS1123Subdomain(name)) == 0
}

func Host(s string) bool {
	if len(s) > 253 || s == "" {
		return false
	}
	for _, p := range strings.Split(s, ".") {
		if !label.MatchString(p) {
			return false
		}
	}
	return true
}
func (s Snapshot) Validate() error {
	if s.Source == "" || s.Version == 0 || !s.Synced {
		return errors.New("incomplete snapshot")
	}
	if s.Format != 0 && s.Format != IndependentFormat {
		return fmt.Errorf("unsupported snapshot format %d", s.Format)
	}
	if s.Format == 0 && (s.Backends != nil || s.Path != "") {
		return errors.New("legacy snapshot contains independent backend data")
	}
	ids := map[string]bool{}
	for _, b := range s.Backends {
		if ids[b.Name] {
			return errors.New("duplicate backend identity")
		}
		ids[b.Name] = true
	}
	seen := map[Ref]bool{}
	for i, d := range s.Ready {
		if seen[d.Ref] || d.Object == "" || !Host(d.Host) || d.EntranceID != "" || d.Path != "" || d.Port != 0 {
			return fmt.Errorf("invalid declaration at index %d", i)
		}
		seen[d.Ref] = true
		if s.Format == 0 {
			if d.Parent == "" || d.Listener == "" || d.Gateway == "" || len(d.Addresses) == 0 || d.Backend != "" {
				return fmt.Errorf("invalid legacy declaration at index %d", i)
			}
			if err := validateAddresses(d.Addresses); err != nil {
				return err
			}
		} else if len(d.Addresses) > 0 || (d.Gateway == "") != (d.Listener == "") || (d.Gateway != "" && d.Parent == "") {
			return fmt.Errorf("invalid independent declaration at index %d", i)
		}
	}
	for _, p := range s.Waiting {
		if p.Object == "" || p.Parent == "" || p.Host != "" && !Host(p.Host) {
			return errors.New("invalid pending reference")
		}
	}
	return nil
}
