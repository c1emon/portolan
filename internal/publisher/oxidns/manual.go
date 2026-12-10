// Existing hosts and redirect files can shadow a managed answer even when its
// value happens to match. Recognize OxiDNS's file selectors before adoption.
package oxidns

import (
	"bufio"
	"fmt"
	"net/netip"
	"os"
	"regexp"
	"strings"

	p "github.com/c1emon/portolan/internal/publisher"
)

func manualRules(path, host string, alias bool) ([]p.Member, error) {
	f, e := os.Open(path)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	var out []p.Member
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		line, _, _ := strings.Cut(lines.Text(), "#")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) < 2 {
			return nil, fmt.Errorf("invalid manual rule")
		}
		kind, pattern, ok := strings.Cut(fields[0], ":")
		if !ok {
			kind = "full"
			pattern = fields[0]
		}
		if kind != "regexp" {
			pattern = strings.ToLower(strings.TrimSuffix(pattern, "."))
		}
		matches := false
		switch kind {
		case "full":
			matches = host == pattern
		case "domain":
			matches = host == pattern || strings.HasSuffix(host, "."+pattern)
		case "keyword":
			matches = strings.Contains(host, pattern)
		case "regexp":
			matches, e = regexp.MatchString(pattern, host)
			if e != nil {
				return nil, fmt.Errorf("unsupported manual regexp")
			}
		default:
			return nil, fmt.Errorf("unsupported manual selector")
		}
		if !matches {
			continue
		}
		for _, data := range fields[1:] {
			typ := "CNAME"
			if !alias {
				ip, e := netip.ParseAddr(data)
				if e != nil {
					return nil, fmt.Errorf("invalid manual address")
				}
				typ = "AAAA"
				if ip.Is4() {
					typ = "A"
				}
				data = ip.String()
			}
			out = append(out, p.Member{ID: "manual:" + fields[0] + ":" + data, ManualOnly: true, Value: p.Value{Type: typ, Data: data}})
		}
	}
	return out, lines.Err()
}
