package config

import (
	"testing"
	"time"
)

func TestDockerConfig(t *testing.T) {
	a := Agent{Provider: "docker", Docker: &Docker{Endpoint: "tcp://proxy:2375"}}
	d, g, e := a.DockerSettings()
	i, _ := a.PollInterval()
	if e != nil || g != 24*time.Hour || i != time.Minute || d.Removal.Mode != "grace" || d.Traefik.Enabled {
		t.Fatal(e)
	}
	for _, bad := range []string{"tcp://user:secret@proxy:123", "tcp://proxy:123?token=x", "tcp://proxy:0", "unix:///docker.sock", "tcp://proxy:123/path"} {
		a.Docker.Endpoint = bad
		if _, _, e := a.DockerSettings(); e == nil {
			t.Fatal("endpoint accepted")
		}
	}
	for _, change := range []func(*Agent){func(a *Agent) { a.Path = "f" }, func(a *Agent) { a.Nacos = &Nacos{} }, func(a *Agent) { a.Namespaces = []string{} }, func(a *Agent) { a.Docker.Removal.Mode = "drop" }, func(a *Agent) { a.Docker.Removal.GracePeriod = "-1h" }, func(a *Agent) { a.Docker.Traefik.Enabled = true }} {
		b := a
		copy := d
		b.Docker = &copy
		change(&b)
		if _, _, e := b.DockerSettings(); e == nil {
			t.Fatal("bad setting accepted")
		}
	}
}
