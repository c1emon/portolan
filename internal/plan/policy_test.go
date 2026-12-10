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

func TestIndependentBindingAuthorization(t *testing.T) {
	binding := Binding{Source: "file", Entrance: "edge", DefaultPolicy: "publish", AllowedPolicies: []string{"publish"}, DefaultBackend: "local", AllowedBackends: []string{"local"}}
	for _, tc := range []struct {
		name  string
		edit  func(*Platform)
		valid bool
	}{
		{"valid", func(*Platform) {}, true},
		{"ambiguous", func(f *Platform) { f.Bindings = append(f.Bindings, binding) }, false},
		{"invalid gateway namespace", func(f *Platform) {
			f.BackendSources["local"] = BackendSource{Source: "sea", Gateway: "wrong.ns/public"}
		}, false},
		{"unknown backend", func(f *Platform) { delete(f.BackendSources, "local") }, false},
		{"unauthorized backend default", func(f *Platform) { f.Bindings[0].DefaultBackend = "remote" }, false},
		{"unauthorized policy default", func(f *Platform) { f.Bindings[0].AllowedPolicies = nil }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := Platform{Bindings: []Binding{binding}, Policies: map[string]Policy{"publish": {Mode: "manual"}}, BackendSources: map[string]BackendSource{"local": {Source: "file"}}}
			tc.edit(&f)
			if err := f.Validate(nil); (err == nil) != tc.valid {
				t.Fatalf("validation = %v", err)
			}
		})
	}
}
