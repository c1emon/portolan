// Package file reads a complete source snapshot from one YAML document.
package file

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	p "github.com/c1emon/portolan/internal/publication"
	"go.yaml.in/yaml/v3"
)

type Reader struct {
	Path, Source string
	Interval     time.Duration
}

// Read reopens the configured path so atomic replacements are observed.
func (r Reader) Read() (p.Snapshot, error) {
	f, err := openPath(r.Path)
	if err != nil {
		return p.Snapshot{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return p.Snapshot{}, err
	}
	if !info.Mode().IsRegular() {
		return p.Snapshot{}, fmt.Errorf("%s: expected a regular file", r.Path)
	}
	contents, err := io.ReadAll(f)
	if err != nil {
		return p.Snapshot{}, fmt.Errorf("%s: read: %w", r.Path, err)
	}
	s, err := Decode(bytes.NewReader(contents))
	if err != nil {
		return p.Snapshot{}, fmt.Errorf("%s: %w", r.Path, err)
	}
	s.Source, s.Path = r.Source, r.Path
	return s, nil
}

func (r Reader) Watch(ctx context.Context, report func(context.Context, p.Snapshot) error, onError func(error)) error {
	if r.Interval <= 0 {
		return errors.New("file polling interval must be positive")
	}
	ticker := time.NewTicker(r.Interval)
	defer ticker.Stop()
	for {
		s, err := r.Read()
		if err == nil {
			err = report(ctx, s)
		}
		if err != nil {
			onError(err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func fields(n *yaml.Node, allowed ...string) (map[string]*yaml.Node, error) {
	if n.Kind != yaml.MappingNode || n.ShortTag() != "!!map" {
		return nil, fmt.Errorf("line %d: expected a mapping", n.Line)
	}
	out := make(map[string]*yaml.Node, len(n.Content)/2)
	for i := 0; i < len(n.Content); i += 2 {
		key := n.Content[i]
		if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" || !slices.Contains(allowed, key.Value) {
			return nil, fmt.Errorf("line %d: unknown field (allowed: %s)", key.Line, strings.Join(allowed, ", "))
		}
		if out[key.Value] != nil {
			return nil, fmt.Errorf("line %d: duplicate %s", key.Line, key.Value)
		}
		out[key.Value] = n.Content[i+1]
	}
	return out, nil
}

func list(n *yaml.Node) bool { return n.Kind == yaml.SequenceNode && n.ShortTag() == "!!seq" }

func identifier(m map[string]*yaml.Node, key string, optional bool) (string, error) {
	n := m[key]
	if n == nil {
		if optional {
			return "", nil
		}
		return "", fmt.Errorf("missing %s", key)
	}
	if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!str" || !p.Host(n.Value) {
		return "", fmt.Errorf("line %d: invalid %s", n.Line, key)
	}
	return n.Value, nil
}

func backend(n *yaml.Node) (p.Backend, error) {
	var b p.Backend
	m, err := fields(n, "name", "addresses", "port")
	if err != nil {
		return b, err
	}
	if b.Name, err = identifier(m, "name", false); err != nil {
		return b, err
	}
	b.Object = b.Name
	ips := m["addresses"]
	if ips == nil || !list(ips) || len(ips.Content) == 0 {
		return b, errors.New("addresses must be a nonempty list")
	}
	for _, v := range ips.Content {
		ip, err := netip.ParseAddr(v.Value)
		if v.Kind != yaml.ScalarNode || v.ShortTag() != "!!str" || err != nil || ip.Zone() != "" {
			return b, fmt.Errorf("line %d: invalid backend IP", v.Line)
		}
		b.Addresses = append(b.Addresses, ip.Unmap().String())
	}
	slices.Sort(b.Addresses)
	b.Addresses = slices.Compact(b.Addresses)
	if port := m["port"]; port != nil {
		if port.Kind != yaml.ScalarNode || port.ShortTag() != "!!int" || port.Decode(&b.Port) != nil || b.Port < 1 || b.Port > 65535 {
			return b, fmt.Errorf("line %d: port must be an integer from 1 to 65535", port.Line)
		}
	}
	return b, nil
}

func declaration(n *yaml.Node) (p.Declaration, error) {
	var d p.Declaration
	m, err := fields(n, "hostname", "backend", "policy", "cname", "requireBackend", "inheritRoute")
	if err != nil {
		return d, err
	}
	if d.Host, err = identifier(m, "hostname", false); err != nil {
		return d, err
	}
	d.Object = d.Host
	if d.Backend, err = identifier(m, "backend", true); err != nil {
		return d, err
	}
	if d.CNAME, err = identifier(m, "cname", true); err != nil {
		return d, err
	}
	for key, dst := range map[string]*bool{"requireBackend": &d.RequireBackend, "inheritRoute": &d.InheritRoute} {
		if v := m[key]; v != nil {
			if d.CNAME == "" || v.Kind != yaml.ScalarNode || v.ShortTag() != "!!bool" || v.Decode(dst) != nil {
				return d, fmt.Errorf("%s requires cname and a boolean", key)
			}
		}
	}
	if !d.ValidAlias() {
		return d, errors.New("invalid cname target, backend conflict or inheritRoute without requireBackend")
	}
	d.Policy, err = identifier(m, "policy", true)
	return d, err
}

// Parser errors may echo contents such as anchor names. Keep their location.
func syntaxError(err error) error {
	if msg, ok := strings.CutPrefix(err.Error(), "yaml: line "); ok {
		if line, _, ok := strings.Cut(msg, ":"); ok {
			if n, e := strconv.Atoi(line); e == nil {
				return fmt.Errorf("line %d: invalid YAML syntax", n)
			}
		}
	}
	return errors.New("invalid YAML syntax")
}

// Decode validates and normalizes a complete document without assigning source identity.
func Decode(r io.Reader) (p.Snapshot, error) {
	var doc yaml.Node
	dec := yaml.NewDecoder(r)
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return p.Snapshot{}, errors.New("empty YAML document")
		}
		return p.Snapshot{}, syntaxError(err)
	}
	if err := dec.Decode(new(yaml.Node)); err != io.EOF {
		if err != nil {
			return p.Snapshot{}, syntaxError(err)
		}
		return p.Snapshot{}, errors.New("expected one YAML document")
	}
	root, err := fields(doc.Content[0], "backends", "publications")
	if err != nil {
		return p.Snapshot{}, err
	}
	s := p.Snapshot{Synced: true, Format: p.IndependentFormat}
	for _, key := range []string{"backends", "publications"} {
		items := root[key]
		if items == nil {
			continue
		}
		if !list(items) {
			return p.Snapshot{}, fmt.Errorf("line %d: %s must be a list", items.Line, key)
		}
		seen := map[string]bool{}
		for i, item := range items.Content {
			var id string
			if key == "backends" {
				var b p.Backend
				b, err = backend(item)
				id = b.Name
				s.Backends = append(s.Backends, b)
			} else {
				var d p.Declaration
				d, err = declaration(item)
				id = d.Host
				s.Ready = append(s.Ready, d)
			}
			if err != nil {
				return p.Snapshot{}, fmt.Errorf("%s[%d] at line %d: %w", key, i, item.Line, err)
			}
			if seen[id] {
				return p.Snapshot{}, fmt.Errorf("%s[%d] at line %d: duplicate object", key, i, item.Line)
			}
			seen[id] = true
		}
	}
	if len(s.Ready) == 0 && len(s.Backends) == 0 && len(root) != 2 {
		return p.Snapshot{}, errors.New("clearing requires explicit empty backends and publications lists")
	}
	slices.SortFunc(s.Backends, func(a, b p.Backend) int { return strings.Compare(a.Name, b.Name) })
	slices.SortFunc(s.Ready, func(a, b p.Declaration) int { return strings.Compare(a.Host, b.Host) })
	return s, nil
}
