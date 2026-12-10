// Package publication describes source snapshots independently of their provider.
package publication

import (
	"errors"
	"net/netip"
	"regexp"
	"strings"
)

type Ref struct{ Object, Parent, Host string }
type Declaration struct {
	Ref
	Gateway, Listener, Policy string
	Addresses                 []string
}
type Pending struct {
	Ref
	Reason string
}
type Snapshot struct {
	Source  string
	Version uint64
	Synced  bool
	Ready   []Declaration
	Waiting []Pending
}

var label = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")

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
	seen := map[Ref]bool{}
	for _, d := range s.Ready {
		if seen[d.Ref] || d.Object == "" || d.Parent == "" || !Host(d.Host) || d.Listener == "" || d.Gateway == "" || len(d.Addresses) == 0 {
			return errors.New("invalid declaration")
		}
		seen[d.Ref] = true
		for _, v := range d.Addresses {
			ip, e := netip.ParseAddr(v)
			if e != nil || ip.Zone() != "" {
				return errors.New("invalid backend IP")
			}
		}
	}
	for _, p := range s.Waiting {
		if p.Object == "" || p.Parent == "" || p.Host != "" && !Host(p.Host) {
			return errors.New("invalid pending reference")
		}
	}
	return nil
}
