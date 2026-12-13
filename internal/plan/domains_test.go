package plan

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestDomainConfig(t *testing.T) {
	for _, rules := range [][]string{nil, {}, {"app.example.com", "*.app.example.com"}} {
		raw, err := json.Marshal(Binding{Source: "test", AllowedDomains: rules})
		var got Binding
		if err != nil || json.Unmarshal(raw, &got) != nil || !reflect.DeepEqual(got.AllowedDomains, rules) || strings.Contains(string(raw), "allowedDomains") != (rules != nil) {
			t.Fatal(string(raw), err)
		}
	}
	for _, v := range []string{`null`, `false`, `"test"`, `[1]`, `[null]`, `[""]`, `["*"]`, `["*."]`, `["a.*.com"]`, `["A.com"]`, `["a.com."]`, `[" a.com"]`, `[".*"]`, `["a..com"]`} {
		var b Binding
		if err := json.Unmarshal([]byte(`{"allowedDomains":`+v+`,"source":"file"}`), &b); err == nil || !strings.Contains(err.Error(), "file") {
			t.Errorf("rule %s: %v", v, err)
		}
	}
	if json.Unmarshal([]byte(`{"allowedDomain":[]}`), new(Binding)) == nil {
		t.Fatal("unknown field accepted")
	}
}

func TestDomainSelection(t *testing.T) {
	b := Binding{Source: "sea", Gateway: "gw/public", DefaultBackend: "vip", AllowedBackends: []string{"vip"}, DefaultPolicy: "p"}
	f := Platform{Policies: map[string]Policy{"p": {}}}
	for listener, rules := range map[string][]string{"limited": {"api.example.com", "*.app.example.com"}, "legacy": nil, "closed": {}} {
		b.Listener, b.AllowedDomains = listener, rules
		f.Bindings = append(f.Bindings, b)
	}
	for _, tc := range []struct {
		listener, host, backend, policy string
		ok                              bool
	}{
		{"limited", "api.example.com", "", "", true}, {"limited", "x.app.example.com", "", "", true}, {"limited", "x.y.app.example.com", "", "", true},
		{"limited", "app.example.com", "", "", false}, {"limited", "badapp.example.com", "", "", false}, {"limited", "x.api.example.com", "", "", false}, {"limited", "app.example.com.evil", "", "", false},
		{"limited", "api.example.com", "other", "", false}, {"limited", "api.example.com", "", "other", false}, {"closed", "api.example.com", "", "", false}, {"legacy", "app.example.com", "", "", true},
	} {
		c := Claim{Source: b.Source}
		c.Gateway, c.Listener, c.Host, c.Backend, c.Policy = b.Gateway, tc.listener, tc.host, tc.backend, tc.policy
		if _, err := f.Select(c); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
