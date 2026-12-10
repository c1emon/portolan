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
