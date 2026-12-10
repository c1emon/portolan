package plan

import "testing"

func TestExclusiveRecordSources(t *testing.T) {
	target := Target{Type: "cloudflare"}
	for _, r := range []Record{{Mode: "cname", Target: "edge.example", Source: "backend"}, {Mode: "cname", Target: "192.0.2.4"}, {Mode: "address", Source: "backend", Addresses: []string{"192.0.2.4"}}, {Mode: "address", Source: "platform"}, {Mode: "address", Source: "platform", Target: "edge.example"}, {Mode: "address", Source: "platform", Addresses: []string{"invalid"}}} {
		if _, e := values(target, Options{Record: &r}, []string{"192.0.2.1"}); e == nil {
			t.Errorf("accepted invalid record %+v", r)
		}
	}
}
