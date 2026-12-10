package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
	"github.com/c1emon/portolan/internal/publisher/caddy"
	"github.com/c1emon/portolan/internal/publisher/cloudflare"
	"github.com/c1emon/portolan/internal/publisher/oxidns"
)

type Connection struct {
	URL, CredentialRef, Username, Server, Identity, Listen, ZoneID, File, Resolver, Probe, IdentityName string
	LocalResolver                                                                                       string
	Insert                                                                                              *int
	ManualZones, ManualHosts, ManualAliases                                                             []string
}
type Controller struct {
	Platform                    plan.Platform
	Connections                 map[string]Connection
	SourceCredentials           map[string]string
	AdminCredential             string
	Listen, Database, Cert, Key string
}
type Agent struct {
	Source, Controller, CredentialRef, Database, Kubeconfig string
	Namespaces                                              []string
}

// SameTargetScopes permits policy and credential-binding updates during an
// outage when the configured target connections and management scopes match.
func (c Controller) SameTargetScopes(next Controller) bool {
	if !reflect.DeepEqual(c.Connections, next.Connections) || len(c.Platform.Targets) != len(next.Platform.Targets) {
		return false
	}
	for id, t := range c.Platform.Targets {
		n, ok := next.Platform.Targets[id]
		if !ok || t.Zone != n.Zone || t.Type != n.Type || t.View != n.View {
			return false
		}
	}
	return true
}

func Read(path string, out any) error {
	b, e := os.ReadFile(path)
	if e != nil {
		return e
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if e = d.Decode(out); e != nil {
		return fmt.Errorf("invalid config: %w", e)
	}
	if d.Decode(new(any)) != io.EOF {
		return fmt.Errorf("trailing configuration")
	}
	return nil
}
func Secret(ref string) (string, error) {
	s := os.Getenv(ref)
	if ref == "" || s == "" {
		return "", errors.New("credential reference unavailable")
	}
	return s, nil
}
func SafeURL(s string) bool {
	u, e := url.Parse(s)
	if e != nil || u.User != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && Loopback(u.Hostname())
}
func Loopback(host string) bool { return host == "localhost" || net.ParseIP(host).IsLoopback() }
func HTTP() *http.Client {
	return &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func (c Controller) Adapters() (map[string]pub.Adapter, error) {
	out := map[string]pub.Adapter{}
	for id, t := range c.Platform.Targets {
		v, ok := c.Connections[id]
		if !ok {
			return nil, fmt.Errorf("missing connection %s", id)
		}
		token := ""
		var e error
		if v.CredentialRef != "" {
			token, e = Secret(v.CredentialRef)
			if e != nil {
				return nil, e
			}
		}
		switch t.Type {
		case "caddy":
			if !SafeURL(v.URL) || !p.Host(v.Server) || v.Listen == "" || v.Identity == "" {
				return nil, fmt.Errorf("invalid Caddy connection")
			}
			insert := -1
			if v.Insert != nil {
				insert = *v.Insert
				if insert < 0 {
					return nil, fmt.Errorf("invalid insertion point")
				}
			}
			out[id] = &caddy.Adapter{URL: v.URL, Token: token, Server: v.Server, Listen: v.Listen, Identity: v.Identity, Insert: insert, Client: HTTP()}
		case "cloudflare":
			if token == "" || !p.Host(v.ZoneID) {
				return nil, fmt.Errorf("invalid Cloudflare zone or credential")
			}
			out[id] = cloudflare.New(token, v.ZoneID, t.Zone)
		case "oxidns":
			if v.Username != "" && token == "" || !SafeURL(v.URL) || !p.Host(v.Probe) || !p.Host(v.IdentityName) || v.Identity == "" || v.File == "" || v.IdentityName == v.Probe || t.View == "" {
				return nil, fmt.Errorf("invalid OxiDNS connection")
			}
			if _, _, e := net.SplitHostPort(v.Resolver); e != nil {
				return nil, fmt.Errorf("invalid view resolver")
			}
			a := &oxidns.Adapter{File: v.File, Probe: v.Probe, Identity: v.Identity, IdentityName: v.IdentityName, ManualZones: v.ManualZones, ManualHosts: v.ManualHosts, ManualAliases: v.ManualAliases, Runtime: oxidns.Live{Username: v.Username, URL: v.URL, Token: token, Resolver: v.Resolver, Client: HTTP()}}
			if v.LocalResolver != "" {
				if _, _, err := net.SplitHostPort(v.LocalResolver); err != nil || v.LocalResolver == v.Resolver {
					return nil, fmt.Errorf("expected a distinct local-only view resolver")
				}
				a.Local = oxidns.Live{Resolver: v.LocalResolver}
			}
			out[id] = a
		default:
			return nil, fmt.Errorf("unknown publisher type %s", t.Type)
		}
	}
	return out, nil
}
func (c Controller) Tokens() (map[string]string, error) {
	out := map[string]string{}
	admin, e := Secret(c.AdminCredential)
	if e != nil {
		return nil, e
	}
	out[admin] = "@admin"
	for src, ref := range c.SourceCredentials {
		if !p.Host(src) || strings.HasPrefix(src, "@") {
			return nil, fmt.Errorf("invalid source identity")
		}
		s, e := Secret(ref)
		if e != nil {
			return nil, e
		}
		if _, ok := out[s]; ok {
			return nil, fmt.Errorf("credential identities overlap")
		}
		out[s] = src
	}
	return out, nil
}
