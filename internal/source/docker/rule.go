package docker

import (
	"maps"
	"strconv"
	"strings"
	"text/scanner"

	p "github.com/c1emon/portolan/internal/publication"
)

// nil means an unconstrained path predicate. An allocated empty set is
// impossible, so it contributes nothing to a union.
type hosts map[string]bool
type parser struct {
	scanner.Scanner
	token rune
}

func (x *parser) take(t rune) bool {
	if x.token != t {
		return false
	}
	x.token = x.Scan()
	return true
}

func parseRule(rule string) (hosts, bool) {
	if len(rule) > 8192 {
		return nil, false
	}
	var x parser
	x.Init(strings.NewReader(rule))
	x.Mode = scanner.ScanIdents | scanner.ScanStrings | scanner.ScanRawStrings
	x.Error = func(*scanner.Scanner, string) {}
	x.token = x.Scan()
	h, ok := x.union(0)
	return h, ok && x.token == scanner.EOF && x.ErrorCount == 0 && len(h) > 0
}

func (x *parser) union(depth int) (hosts, bool) {
	h, ok := x.intersection(depth)
	for ok && x.token == '|' {
		if x.Peek() != '|' {
			return nil, false
		}
		x.take('|')
		if !x.take('|') {
			return nil, false
		}
		var rhs hosts
		rhs, ok = x.intersection(depth)
		if h == nil || rhs == nil {
			h = nil
		} else {
			maps.Copy(h, rhs)
		}
	}
	return h, ok
}

func (x *parser) intersection(depth int) (hosts, bool) {
	h, ok := x.atom(depth)
	for ok && x.token == '&' {
		if x.Peek() != '&' {
			return nil, false
		}
		x.take('&')
		if !x.take('&') {
			return nil, false
		}
		var rhs hosts
		rhs, ok = x.atom(depth)
		if h == nil {
			h = rhs
		} else if rhs != nil {
			for k := range h {
				if !rhs[k] {
					delete(h, k)
				}
			}
		}
	}
	return h, ok
}

func (x *parser) atom(depth int) (hosts, bool) {
	if depth > 32 {
		return nil, false
	}
	if x.take('(') {
		h, ok := x.union(depth + 1)
		return h, ok && x.take(')')
	}
	name := x.TokenText()
	if !x.take(scanner.Ident) || !x.take('(') {
		return nil, false
	}
	v, e := strconv.Unquote(x.TokenText())
	if e != nil || v == "" || !(x.take(scanner.String) || x.take(scanner.RawString)) || !x.take(')') {
		return nil, false
	}
	switch name {
	case "Host":
		v = hostname(v)
		return hosts{v: true}, p.Host(v)
	case "Path", "PathPrefix":
		return nil, strings.HasPrefix(v, "/")
	}
	return nil, false
}
