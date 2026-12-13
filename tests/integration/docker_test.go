package integration

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/c1emon/portolan/internal/config"
	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
	"github.com/c1emon/portolan/internal/source/docker"
	filesource "github.com/c1emon/portolan/internal/source/file"
	"go.yaml.in/yaml/v3"
)

const dockerDir = "../../examples/docker/"
const dockerServices = "services/services.yaml"

func TestDockerBinding(t *testing.T) {
	var c config.Controller
	if err := config.Read(dockerDir+"controller.json", &c); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CF_DNS_TOKEN", "test")
	ad, err := c.Adapters()
	if err != nil {
		t.Fatal(err)
	}
	caps := map[string][]string{}
	for id, a := range ad {
		caps[id] = a.Types()
	}
	if err := c.Platform.Validate(caps); err != nil {
		t.Fatal(err)
	}
	s, err := (filesource.Reader{Source: "one-file", Path: dockerDir + dockerServices}).Read()
	if err != nil || len(s.Backends) != 1 {
		t.Fatal(err)
	}
	for h, allowed := range map[string]bool{"app.example.com": true, "wiki.app.example.com": true, "example.com": false} {
		claim := plan.Claim{Source: "one-docker", Declaration: p.Declaration{Ref: p.Ref{Host: h, Parent: "docker", Object: "docker/" + h}}}
		b, err := c.Platform.BindingFor(claim)
		if err != nil {
			t.Fatal(err)
		}
		if b.AllowsDomain(h) != allowed || b.DefaultBackend != s.Backends[0].Name || c.Platform.BackendSources[b.DefaultBackend].Source != s.Source {
			t.Fatal(h)
		}
	}
}

func TestDockerExample(t *testing.T) {
	var a, f config.Agent
	var c config.Controller
	for file, dest := range map[string]any{"agent.json": &a, "file.json": &f, "controller.json": &c} {
		if e := config.Read(dockerDir+file, dest); e != nil {
			t.Fatal(e)
		}
	}
	if _, e := docker.New(a); e != nil {
		t.Fatal(e)
	}
	if f.Provider != "file" || a.Database == f.Database || a.Source == f.Source || a.CredentialRef == f.CredentialRef || a.CredentialRef != c.SourceCredentials[a.Source] || f.CredentialRef != c.SourceCredentials[f.Source] {
		t.Fatal("shared or inconsistent identities")
	}
	var compose struct {
		Services map[string]struct {
			Image                    string
			Ports, Volumes, Networks []string
			Environment              map[string]string
		}
	}
	raw, e := os.ReadFile(dockerDir + "compose.yaml")
	if e != nil || yaml.Unmarshal(raw, &compose) != nil {
		t.Fatal("invalid compose")
	}
	d, file, proxy := compose.Services["docker-agent"], compose.Services["file-agent"], compose.Services["socket-proxy"]
	if !slices.Contains(file.Volumes, "./services:/config/services:ro") || f.Path != "/config/"+dockerServices {
		t.Fatal("mount the service directory read-only so atomic file replacement is visible")
	}
	if interval, err := f.PollInterval(); err != nil || interval != 5*time.Second {
		t.Fatal("unexpected File Agent polling interval", interval, err)
	}
	if d.Image == "" || d.Image != file.Image || len(proxy.Ports) != 0 || len(proxy.Networks) != 1 || len(d.Environment) != 1 || len(file.Environment) != 1 || d.Environment[a.CredentialRef] == "" || file.Environment[f.CredentialRef] == "" {
		t.Fatal("compose isolation")
	}
	cfg, e := os.ReadFile(dockerDir + "haproxy.cfg")
	if e != nil || !strings.Contains(string(cfg), "deny unless { method GET } { path -m str /v1.44/info /v1.44/containers/json /v1.44/events }") {
		t.Fatal("proxy paths")
	}
}

func dockerLab(t *testing.T) (*lab, p.Snapshot, p.Snapshot) {
	l := exampleLab(t, dockerDir+"controller.json")
	l.domains(0, host)
	l.domains(1, host)
	file, e := (filesource.Reader{Source: "one-file", Path: dockerDir + dockerServices}).Read()
	if e != nil {
		t.Fatal(e)
	}
	file.Version = 1
	st := docker.State{Source: "one-docker", Services: map[string]docker.Service{"id:web": {Claim: docker.Claim{Hosts: []string{host}}}}}
	s, _ := st.Snapshot()
	s.Version = 1
	return l, file, s
}

func waiting(s p.Snapshot) p.Snapshot {
	s.Version++
	s.Waiting = []p.Pending{{Ref: s.Ready[0].Ref, Reason: "docker_unconfirmed"}}
	s.Ready = []p.Declaration{}
	return s
}

func TestDockerTransferAndFileRefresh(t *testing.T) {
	l, file, s := dockerLab(t)
	file.Ready = []p.Declaration{{Ref: p.Ref{Host: host, Object: "static"}}}
	l.accept(file)
	l.run()
	l.accept(s)
	if l.step("edge", "SNI").Action != "conflict" {
		t.Fatal("no conflict")
	}
	transfer := func(from, to string) error { return l.engine.Transfer(l.ctx, "edge/"+host, from, to) }
	l.accept(waiting(s))
	if transfer(file.Source, s.Source) == nil {
		t.Fatal("waiting destination")
	}
	s.Version = 3
	l.accept(s)
	if e := transfer(file.Source, s.Source); e != nil {
		t.Fatal(e)
	}
	l.run()
	file.Version++
	file.Backends[0].Addresses = []string{"192.0.2.12"}
	l.accept(file)
	l.run()
	if l.targets["edge"].records[host][0].Data != "192.0.2.12:8443" {
		t.Fatal("file refresh")
	}
	if e := transfer(s.Source, file.Source); e != nil {
		t.Fatal(e)
	}
}

func TestDockerWaitingAuthorization(t *testing.T) {
	l, file, s := dockerLab(t)
	l.accept(file)
	l.domains(1, "other.example.com")
	l.accept(s)
	l.run()
	w := waiting(s)
	l.accept(w)
	l.domains(1, host)
	l.restart()
	l.accept(w)
	l.run()
	if len(stateOf(t, l).Owners) != 0 || len(l.targets["edge"].records[host]) != 0 {
		t.Fatal("waiting activated")
	}
	s.Version = 3
	bad := s.Ready[0]
	bad.Host = "denied.example.com"
	bad.Object = "docker/" + bad.Host
	s.Ready = append(s.Ready, bad)
	l.accept(s)
	l.run()
	if len(l.targets["edge"].records[host]) != 1 || len(l.targets["edge"].records[bad.Host]) != 0 {
		t.Fatal("rename isolation")
	}
	s.Ready = s.Ready[:1]
	s.Version++
	s.Ready[0].Backend = "docker-one"
	l.domains(1, "other.example.com")
	l.accept(s)
	l.domains(1, host)
	l.restart()
	l.run()
	src := stateOf(t, l).Sources[s.Source]
	if !src.AwaitingReplay || len(src.Active) != 1 || src.Active[0].Backend != "" {
		t.Fatal("replacement promoted")
	}
	l.accept(waiting(s))
	l.restart()
	l.run()
	if len(l.targets["edge"].records[host]) != 1 {
		t.Fatal("lost association")
	}
	s.Version += 2
	l.accept(s)
	l.run()
	if stateOf(t, l).Sources[s.Source].Active[0].Backend != "docker-one" {
		t.Fatal("recovery")
	}
}

func TestDockerWaitingAdoption(t *testing.T) {
	l, file, s := dockerLab(t)
	l.accept(file)
	l.accept(s)
	edge := l.targets["edge"]
	edge.records[host] = []pub.Member{{ID: "existing", Value: *l.step("edge", "SNI").Want}}
	step := l.step("edge", "SNI")
	if step.Action != "adopt" {
		t.Fatal(step.Action)
	}
	token := controller.Confirmation(step)
	l.accept(waiting(s))
	if l.engine.Adopt(l.ctx, token) == nil || len(stateOf(t, l).Inventory) != 0 {
		t.Fatal("waiting adopted")
	}
}
