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
			f := Platform{Bindings: []Binding{binding}, Policies: map[string]Policy{"publish": {Mode: "manual", Retired: true}}, BackendSources: map[string]BackendSource{"local": {Source: "file"}}}
			tc.edit(&f)
			if err := f.Validate(nil); (err == nil) != tc.valid {
				t.Fatalf("validation = %v", err)
			}
		})
	}
}

func TestRFC2136MergedPolicy(t *testing.T) {
	invalid := 0
	f := Platform{
		Targets:  map[string]Target{"dns": {Type: "rfc2136", Zone: "example.net", View: "internal", Defaults: Options{TTL: &invalid, Record: &Record{Mode: "address", Source: "platform", Addresses: []string{"192.0.2.22"}}}}},
		Policies: map[string]Policy{"publish": {Mode: "manual", Targets: map[string]Options{"dns": {}}}},
	}
	caps := map[string][]string{"dns": {"A", "AAAA", "CNAME"}}
	if err := f.Validate(caps); err == nil {
		t.Fatal("invalid inherited TTL accepted")
	}
	for _, ttl := range []int{0, 1, 2147483647, 2147483648} {
		f.Policies["publish"].Targets["dns"] = Options{TTL: &ttl}
		err := f.Validate(caps)
		if (err == nil) != (ttl == 1 || ttl == 2147483647) {
			t.Fatalf("TTL %d: %v", ttl, err)
		}
	}
	ttl := 60
	proxy := false
	f.Policies["publish"].Targets["dns"] = Options{TTL: &ttl, Proxied: &proxy}
	if err := f.Validate(caps); err == nil {
		t.Fatal("explicit proxied=false accepted")
	}
	f.Policies["publish"].Targets["dns"] = Options{TTL: &ttl, Record: &Record{Mode: "address", Source: "platform", Addresses: []string{"::ffff:192.0.2.22"}}}
	if err := f.Validate(caps); err == nil {
		t.Fatal("unsupported IPv4-mapped AAAA accepted")
	}
	f.Policies["publish"].Targets["dns"] = Options{TTL: &ttl}
	var claim Claim
	claim.Host = "example.net"
	intents, err := f.Resolve(claim, "publish")
	if err != nil || len(intents) != 1 || len(intents[0].Values) != 1 || intents[0].Values[0].Data != "192.0.2.22" {
		t.Fatalf("platform apex: %v, %v", intents, err)
	}
	f.Policies["publish"].Targets["dns"] = Options{TTL: &ttl, Record: &Record{Mode: "cname", Target: "edge.example.org"}}
	if _, err := f.Resolve(claim, "publish"); err == nil {
		t.Fatal("apex alias accepted")
	}
	for _, host := range []string{"outsideexample.net", "_portolan.example.net", "x._portolan.example.net", "_portolan-id.example.net", "x._portolan-id.example.net", "*.example.net"} {
		claim.Host = host
		if _, err := f.Resolve(claim, "publish"); err == nil {
			t.Errorf("accepted invalid host %s", host)
		}
	}
}
