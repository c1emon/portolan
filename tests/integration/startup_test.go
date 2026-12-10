package integration

import (
	"context"
	"errors"
	"net"
	"slices"
	"testing"

	"github.com/c1emon/portolan/internal/controller"
	pub "github.com/c1emon/portolan/internal/publisher"
)

type offlineTarget struct{ pub.Adapter }

func (offlineTarget) Scope(context.Context) (string, error) {
	return "", errors.New("temporarily offline")
}

func TestRestartWithOfflineEntrance(t *testing.T) {
	l := setup(t)
	// Reopen after saving the physical bindings, as the CLI does on restart.
	var err error
	l.engine, err = controller.Open(l.db)
	if err != nil {
		t.Fatal(err)
	}
	edge := l.ad["edge"]
	l.ad["edge"] = offlineTarget{edge}
	offline, err := l.engine.StartTargets(l.ctx, l.cfg.Platform, l.ad)
	if err != nil || !slices.Equal(offline, []string{"edge"}) {
		t.Fatalf("startup: %v, %v", offline, err)
	}
	l.accept(snap(1, route()))
	l.run()
	if s := l.step("internal", "A"); s.Action != "none" {
		t.Fatalf("independent DNS stalled: %+v", s)
	}
	if l.targets["edge"].writes != 0 || l.targets["public"].writes != 0 {
		t.Fatal("offline entrance or dependent DNS written")
	}
	l.ad["edge"] = edge
	offline, err = l.engine.StartTargets(l.ctx, l.cfg.Platform, l.ad)
	if err != nil || len(offline) != 0 {
		t.Fatalf("retry: %v, %v", offline, err)
	}
	l.run()
	if s := l.step("public", "CNAME"); s.Action != "none" {
		t.Fatalf("dependent DNS did not resume: %+v", s)
	}
}

type fileTarget struct {
	pub.Adapter
	writes, reads []string
}

func (t fileTarget) PhysicalKeys(context.Context) ([]string, error) { return t.writes, nil }
func (t fileTarget) ReadOnlyKeys() ([]string, error)                { return t.reads, nil }
func TestFileOwnershipAcrossTargets(t *testing.T) {
	l := setup(t)
	original := l.ad["internal"]
	l.cfg.Platform.Targets["secondary"] = l.cfg.Platform.Targets["internal"]
	secondary := &target{scope: "second-loader", types: original.Types()}
	l.ad["internal"] = fileTarget{original, []string{"primary", "primary.last-good"}, []string{"manual"}}
	l.ad["secondary"] = fileTarget{secondary, []string{"second", "second.last-good"}, []string{"manual"}}
	l.configure() // two readers of manual are allowed.
	l.ad["secondary"] = fileTarget{secondary, []string{"second", "second.last-good"}, []string{"primary.last-good"}}
	if err := l.engine.Configure(l.ctx, l.cfg.Platform, l.ad); err == nil {
		t.Fatal("writer can overwrite a different target's manual rules")
	}
	l.ad["secondary"] = fileTarget{secondary, []string{"primary.last-good", "other"}, nil}
	if err := l.engine.Configure(l.ctx, l.cfg.Platform, l.ad); err == nil {
		t.Fatal("backup can overwrite a different target's primary file")
	}
}

type uncertainPaths struct {
	pub.Adapter
	err error
}

func (f uncertainPaths) PhysicalKeys(context.Context) ([]string, error) { return nil, f.err }
func TestFailureToResolveReloadAddressAtStartup(t *testing.T) {
	l := setup(t)
	l.ad["internal"] = uncertainPaths{l.ad["internal"], &net.DNSError{Err: "temporary failure", Name: "loader.invalid", IsTimeout: true}}
	waiting, err := l.engine.StartTargets(l.ctx, l.cfg.Platform, l.ad)
	if err != nil || !slices.Equal(waiting, []string{"internal"}) {
		t.Fatalf("waiting %v, error %v", waiting, err)
	}
	l.accept(snap(1, route()))
	l.run()
	if l.targets["public"].writes == 0 || l.targets["internal"].writes != 0 {
		t.Fatal("temporary path lookup failure was not isolated")
	}
	l.ad["internal"] = uncertainPaths{l.ad["internal"], errors.New("backup overlaps manual rules")}
	if _, err := l.engine.StartTargets(l.ctx, l.cfg.Platform, l.ad); err == nil {
		t.Fatal("known path collision accepted")
	}
}
