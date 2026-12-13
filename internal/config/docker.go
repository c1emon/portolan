package config

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Docker struct {
	Endpoint string
	Traefik  Traefik
	Removal  struct{ Mode, GracePeriod string }
}
type Traefik struct {
	Enabled, RequireTLS bool
	EntryPoints         []string
}

func (a Agent) DockerSettings() (Docker, time.Duration, error) {
	var d Docker
	if a.Provider != "docker" || a.Docker == nil || a.Path != "" || a.Nacos != nil || a.Kubeconfig != "" || a.GatewayBackends != nil || a.Namespaces != nil {
		return d, 0, errors.New("docker requires dedicated settings")
	}
	d = *a.Docker
	u, err := url.Parse(d.Endpoint)
	if err != nil || u.Scheme != "tcp" || u.User != nil || u.Hostname() == "" || strings.ContainsAny(d.Endpoint, "?#%") || u.Path != "" {
		return d, 0, errors.New("invalid docker proxy endpoint")
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 {
		return d, 0, errors.New("invalid docker proxy port")
	}
	// Keep the validated settings reusable, including a canonical scheme.
	d.Endpoint = u.String()
	if d.Traefik.Enabled && len(d.Traefik.EntryPoints) == 0 {
		return d, 0, errors.New("docker traefik requires entryPoints")
	}
	for _, ep := range d.Traefik.EntryPoints {
		if ep == "" || strings.ContainsAny(ep, ", \t\r\n") {
			return d, 0, errors.New("invalid docker entryPoint")
		}
	}
	if d.Removal.Mode == "" {
		d.Removal.Mode = "grace"
	}
	if d.Removal.Mode != "grace" && d.Removal.Mode != "retain" {
		return d, 0, errors.New("invalid docker removal mode")
	}
	if d.Removal.GracePeriod == "" {
		d.Removal.GracePeriod = "24h"
	}
	grace, err := time.ParseDuration(d.Removal.GracePeriod)
	if err != nil || grace <= 0 {
		return d, 0, errors.New("invalid docker gracePeriod")
	}
	return d, grace, nil
}
