package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
	"github.com/c1emon/portolan/internal/publisher/caddy"
	"github.com/c1emon/portolan/internal/publisher/cloudflare"
	"github.com/c1emon/portolan/internal/publisher/rfc2136"
)

type Connection struct {
	URL, CredentialRef, Server, Identity, Listen, ZoneID, KeyName string
	Insert                                                        *int
}

// ListenAddresses keeps a canonical order for whole-configuration reloads.
type ListenAddresses []string

func (a *ListenAddresses) UnmarshalJSON(data []byte) error {
	var values []string
	if data[0] == '"' {
		var value string
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		values = []string{value}
	} else if err := json.Unmarshal(data, &values); err != nil {
		return errors.New("listen must be an address or address array")
	}
	if len(values) == 0 {
		return errors.New("listen must not be empty")
	}
	slices.Sort(values)
	for i, addr := range values {
		_, port, err := net.SplitHostPort(addr)
		if err != nil || port == "" || strings.IndexFunc(addr, unicode.IsSpace) >= 0 {
			return errors.New("invalid listen address")
		}
		if _, err := net.LookupPort("tcp", port); err != nil {
			return errors.New("invalid listen port")
		}
		if i > 0 && addr == values[i-1] {
			return errors.New("duplicate listen address")
		}
	}
	*a = values
	return nil
}

type Controller struct {
	Platform            plan.Platform
	Connections         map[string]Connection
	SourceCredentials   map[string]string
	AdminCredential     string
	Listen              ListenAddresses
	Database, Cert, Key string
}
type Nacos struct {
	URL, NamespaceID, GroupName, DataID, UsernameRef, PasswordRef string
}

type Agent struct {
	Docker                                                  *Docker `json:",omitempty"`
	Nacos                                                   *Nacos  `json:",omitempty"`
	Source, Controller, CredentialRef, Database, Kubeconfig string
	Provider, Path                                          string
	PollSeconds                                             *int
	GatewayBackends                                         map[string]string
	Namespaces                                              []string
}

// PollInterval returns the interval used by the polling providers.
func (a Agent) PollInterval() (time.Duration, error) {
	if a.PollSeconds == nil {
		if a.Provider == "docker" {
			return time.Minute, nil
		}
		return 10 * time.Second, nil
	}
	seconds := int64(*a.PollSeconds)
	if seconds <= 0 || seconds > math.MaxInt64/int64(time.Second) {
		return 0, errors.New("pollSeconds must be a positive representable interval")
	}
	return time.Duration(seconds) * time.Second, nil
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
	// The standard decoder accepts duplicate keys and matches struct fields
	// without regard to case. Check for shadowed configuration before use.
	if err := CheckUniqueJSONKeys(b); err != nil {
		return err
	}
	if c, ok := out.(*Controller); ok {
		if err := c.checkPublishers(); err != nil {
			return err
		}
		if len(c.Listen) == 0 {
			return errors.New("controller listen is required")
		}
	}
	return nil
}

// CheckUniqueJSONKeys rejects shadowed fields in an already decoded JSON document.
func CheckUniqueJSONKeys(b []byte) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return uniqueKeys(d)
}

func uniqueKeys(d *json.Decoder) error {
	t, err := d.Token()
	if err != nil {
		return err
	}
	switch t {
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return err
			}
			// Match the case folding used by encoding/json, including long S and Kelvin sign.
			name := strings.Map(foldKeyRune, key.(string))
			if seen[name] {
				return fmt.Errorf("duplicate configuration field at byte %d", d.InputOffset())
			}
			seen[name] = true
			if err := uniqueKeys(d); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for d.More() {
			if err := uniqueKeys(d); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = d.Token()
	return err
}

// Choose the smallest rune in the SimpleFold cycle, as encoding/json does.
func foldKeyRune(r rune) rune {
	for {
		next := unicode.SimpleFold(r)
		if next <= r {
			return next
		}
		r = next
	}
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

// Reject retired publishers before resolving even unrelated credentials.
func (c Controller) checkPublishers() error {
	var removed, unknown []string
	for id, t := range c.Platform.Targets {
		switch t.Type {
		case "caddy", "cloudflare", "rfc2136":
		case "oxidns":
			removed = append(removed, id)
		default:
			unknown = append(unknown, id)
		}
	}
	if len(removed) > 0 {
		slices.Sort(removed)
		return fmt.Errorf("publisher type oxidns removed for targets %q", removed)
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return fmt.Errorf("unknown publisher type for targets %q", unknown)
	}
	return nil
}
func (c Controller) Adapters() (map[string]pub.Adapter, error) {
	if err := c.checkPublishers(); err != nil {
		return nil, err
	}
	out := map[string]pub.Adapter{}
	for id, t := range c.Platform.Targets {
		v, ok := c.Connections[id]
		if !ok {
			return nil, fmt.Errorf("missing connection %s", id)
		}
		if v.KeyName != "" && t.Type != "rfc2136" {
			return nil, fmt.Errorf("connection %s: keyName requires an RFC 2136 target", id)
		}
		token := ""
		var e error
		if v.CredentialRef != "" {
			token, e = Secret(v.CredentialRef)
			if e != nil {
				return nil, fmt.Errorf("connection %s: %w", id, e)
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
		case "rfc2136":
			allowed := Connection{Server: v.Server, KeyName: v.KeyName, Identity: v.Identity, CredentialRef: v.CredentialRef}
			if !reflect.DeepEqual(v, allowed) || strings.TrimSpace(t.View) == "" || t.Port != 0 {
				return nil, fmt.Errorf("connection %s: RFC 2136 requires a view and only server, keyName, identity and credentialRef", id)
			}
			a, err := rfc2136.New(v.Server, t.Zone, v.KeyName, v.Identity, token)
			if err != nil {
				return nil, fmt.Errorf("connection %s: %w", id, err)
			}
			out[id] = a
		default:
			return nil, fmt.Errorf("unknown publisher type %s", t.Type)
		}
	}
	return out, nil
}
func (c Controller) Tokens() (map[string]string, error) {
	if err := c.checkPublishers(); err != nil {
		return nil, err
	}
	out := map[string]string{}
	admin, e := Secret(c.AdminCredential)
	if e != nil {
		return nil, e
	}
	out[admin] = "@admin"
	for _, backend := range c.Platform.BackendSources {
		if _, ok := c.SourceCredentials[backend.Source]; !ok {
			return nil, errors.New("backend address source has no configured credential")
		}
	}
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
