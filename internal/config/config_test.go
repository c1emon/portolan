package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/c1emon/portolan/internal/plan"
)

func TestDuplicateAddressSourceFailsClosed(t *testing.T) {
	for _, doc := range []string{
		`{"platform":{"backendSources":{"gw":{"source":"sea"},"gw":{"source":"file"}}}}`,
		`{"platform":{"backendSources":{"gw":{"source":"sea"}},"BackendSources":{"gw":{"source":"file"}}}}`,
	} {
		path := filepath.Join(t.TempDir(), "controller.json")
		if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		if err := Read(path, new(Controller)); err == nil || !strings.Contains(err.Error(), "duplicate") {
			t.Fatalf("expected duplicate diagnostic: %v", err)
		}
	}
}
func TestAddressSourceRequiresConfiguredCredential(t *testing.T) {
	t.Setenv("PORTOLAN_ADMIN_FIXTURE", "admin-fixture")
	c := Controller{AdminCredential: "PORTOLAN_ADMIN_FIXTURE", Platform: plan.Platform{BackendSources: map[string]plan.BackendSource{"gw": {Source: "sea"}}}}
	if _, err := c.Tokens(); err == nil {
		t.Fatal("uncredentialed backend source accepted")
	}
}

func TestRFC2136ConnectionValidation(t *testing.T) {
	var c Controller
	if err := Read(filepath.Join("..", "..", "examples", "rfc2136", "controller.json"), &c); err != nil {
		t.Fatal(err)
	}
	original := c.Connections["internal"]
	for _, tc := range []struct {
		name string
		edit func(*Connection)
	}{
		{"missing port", func(v *Connection) { v.Server = "dns.example.org" }},
		{"zero port", func(v *Connection) { v.Server = "dns.example.org:0" }},
		{"invalid port", func(v *Connection) { v.Server = "[::1]:65536" }},
		{"named port", func(v *Connection) { v.Server = "dns.example.org:dns" }},
		{"missing server", func(v *Connection) { v.Server = ":53" }},
		{"missing identity", func(v *Connection) { v.Identity = "" }},
		{"invalid key name", func(v *Connection) { v.KeyName = "a..b" }},
		{"missing reference", func(v *Connection) { v.CredentialRef = "" }},
		{"unsupported URL", func(v *Connection) { v.URL = "http://localhost" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(original.CredentialRef, "QUJDREVGR0hJSktMTU5PUA==")
			conn := original
			tc.edit(&conn)
			c.Connections["internal"] = conn
			if _, err := c.Adapters(); err == nil {
				t.Fatal("invalid connection accepted")
			}
		})
	}
	c.Connections["internal"] = original
	for _, secret := range []string{"", "sensitive-invalid!", "QUJDREVGR0hJSktMTU5PUA==\n"} {
		t.Setenv(original.CredentialRef, secret)
		if _, err := c.Adapters(); err == nil || secret != "" && strings.Contains(err.Error(), strings.TrimSpace(secret)) {
			t.Fatal("credential accepted or exposed")
		}
	}
}
