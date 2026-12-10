package integration

import (
	"path/filepath"
	"testing"

	"github.com/c1emon/portolan/internal/config"
	"github.com/c1emon/portolan/internal/plan"
	filesource "github.com/c1emon/portolan/internal/source/file"
	"github.com/c1emon/portolan/internal/source/gatewayapi"
)

func TestFileExampleConfigs(t *testing.T) {
	root := filepath.Join("..", "..")
	dir := filepath.Join(root, "examples", "file")
	var file, sea config.Agent
	var controller config.Controller
	for name, out := range map[string]any{"agent.json": &file, "sea-agent.json": &sea, "controller.json": &controller} {
		if err := config.Read(filepath.Join(dir, name), out); err != nil {
			t.Fatal(err)
		}
	}
	for _, ref := range controller.SourceCredentials {
		t.Setenv(ref, ref)
	}
	t.Setenv(controller.AdminCredential, "admin")
	t.Setenv("CF_DNS_TOKEN", "test-cloudflare")
	if _, err := controller.Tokens(); err != nil {
		t.Fatal(err)
	}
	adapters, err := controller.Adapters()
	if err != nil {
		t.Fatal(err)
	}
	caps := map[string][]string{}
	for id, a := range adapters {
		caps[id] = a.Types()
	}
	if err := controller.Platform.Validate(caps); err != nil {
		t.Fatal(err)
	}
	if file.Provider != "file" || file.Database == sea.Database || file.Database == controller.Database || file.CredentialRef != controller.SourceCredentials[file.Source] || sea.CredentialRef != controller.SourceCredentials[sea.Source] {
		t.Fatal("inconsistent example identities")
	}
	if err := (gatewayapi.Reader{Source: sea.Source, GatewayBackends: sea.GatewayBackends, Namespaces: sea.Namespaces}).Validate(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := (filesource.Reader{Source: file.Source, Path: filepath.Join(root, file.Path)}).Read()
	if err != nil {
		t.Fatal(err)
	}
	for _, backend := range snapshot.Backends {
		if controller.Platform.BackendSources[backend.Name].Source != file.Source {
			t.Fatal("file cannot define example backend")
		}
	}
	for _, d := range snapshot.Ready {
		c := plan.Claim{Source: file.Source, Declaration: d}
		b, err := controller.Platform.BindingFor(c)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := controller.Platform.Select(c); err != nil {
			t.Fatal(err)
		}
		id, err := b.SelectBackend(d.Backend)
		if err != nil {
			t.Fatal(err)
		}
		src := controller.Platform.BackendSources[id]
		if src.Source == sea.Source && sea.GatewayBackends[id] != src.Gateway {
			t.Fatal("Sea gateway mismatch")
		}
	}
}
