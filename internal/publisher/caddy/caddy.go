// Package caddy updates a single layer4 server under Caddy's ETag precondition.
package caddy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"

	"golang.org/x/net/idna"

	p "github.com/c1emon/portolan/internal/publisher"
)

type Adapter struct {
	URL, Server, Identity, Listen, Token string
	Insert                               int
	Client                               *http.Client
}

func (a *Adapter) Types() []string { return []string{"SNI"} }
func (a *Adapter) request(ctx context.Context, method string, b []byte, tag string) (*http.Response, error) {
	r, e := http.NewRequestWithContext(ctx, method, a.URL+"/config/apps/layer4/servers/"+url.PathEscape(a.Server), bytes.NewReader(b))
	if e != nil {
		return nil, e
	}
	if a.Token != "" {
		r.Header.Set("Authorization", "Bearer "+a.Token)
	}
	r.Header.Set("Content-Type", "application/json")
	if tag != "" {
		r.Header.Set("If-Match", tag)
	}
	return a.Client.Do(r)
}

type obj = map[string]json.RawMessage

func raw(v any) json.RawMessage    { b, _ := json.Marshal(v); return b }
func str(b json.RawMessage) string { var s string; _ = json.Unmarshal(b, &s); return s }
func (a *Adapter) load(ctx context.Context) (obj, []obj, string, error) {
	res, e := a.request(ctx, "GET", nil, "")
	if e != nil {
		return nil, nil, "", e
	}
	defer res.Body.Close()
	var server obj
	var routes []obj
	var listen []string
	if res.StatusCode != 200 || json.NewDecoder(io.LimitReader(res.Body, 8<<20)).Decode(&server) != nil || a.Identity == "" || str(server["@id"]) != a.Identity || json.Unmarshal(server["listen"], &listen) != nil || !slices.Contains(listen, a.Listen) {
		return nil, nil, "", fmt.Errorf("Caddy server identity or listen address unconfirmed")
	}
	if b := server["routes"]; b != nil && json.Unmarshal(b, &routes) != nil {
		return nil, nil, "", fmt.Errorf("invalid Caddy routes")
	}
	return server, routes, res.Header.Get("ETag"), nil
}
func (a *Adapter) Scope(ctx context.Context) (string, error) {
	_, _, _, e := a.load(ctx)
	return "caddy/" + a.Identity, e
}

type matcher struct {
	TLS struct {
		SNI []string `json:"sni"`
	} `json:"tls"`
}

func route(host, data, id string) obj {
	var ups []map[string][]string
	for _, d := range strings.Split(data, ",") {
		ups = append(ups, map[string][]string{"dial": {d}})
	}
	return obj{"@id": raw(id), "match": raw([]any{map[string]any{"tls": map[string]any{"sni": []string{host}}}}), "handle": raw([]any{map[string]any{"handler": "proxy", "upstreams": ups}})}
}
func equal(a, b json.RawMessage) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// Only a disjoint simple SNI matcher proves that a preceding route is harmless.
func inspect(routes []obj, host, tag string, insert int) (p.View, int) {
	v := p.View{Revision: tag}
	index := -1
	firstBarrier := len(routes)
	for n, r := range routes {
		var ms []matcher
		simple := json.Unmarshal(r["match"], &ms) == nil && len(ms) == 1 && len(ms[0].TLS.SNI) > 0
		if simple {
			simple = equal(r["match"], raw(ms))
		}
		if !simple {
			firstBarrier = min(firstBarrier, n)
			continue
		}
		names := ms[0].TLS.SNI
		if !slices.ContainsFunc(names, func(name string) bool {
			ascii, err := idna.ToASCII(name)
			return err == nil && strings.EqualFold(ascii, host)
		}) {
			for _, h := range names {
				if strings.ContainsAny(h, "*{") {
					firstBarrier = min(firstBarrier, n)
				}
			}
			continue
		}
		if len(names) != 1 || index >= 0 {
			v.Conflict = "shared or duplicate SNI matcher"
			continue
		}
		index = n
		var handlers []struct{ Upstreams []struct{ Dial []string } }
		_ = json.Unmarshal(r["handle"], &handlers)
		var ds []string
		if len(handlers) == 1 {
			for _, up := range handlers[0].Upstreams {
				if len(up.Dial) == 1 {
					ds = append(ds, up.Dial[0])
				}
			}
		}
		id := str(r["@id"])
		if id == "" {
			id = fmt.Sprintf("manual-%x", sha256.Sum256(raw(r)))
		}
		if len(ds) == 0 || !equal(r["handle"], route(host, strings.Join(ds, ","), id)["handle"]) {
			v.Conflict = "unsupported SNI handler"
			continue
		}
		slices.Sort(ds)
		m := p.Member{ID: id, Value: p.Value{Type: "SNI", Data: strings.Join(ds, ",")}}
		m.Proof, _ = strings.CutPrefix(id, "portolan-")
		if !strings.HasPrefix(id, "portolan-") {
			m.Proof = ""
		}
		v.Members = append(v.Members, m)
	}
	at := index
	if at < 0 {
		at = insert
		if at < 0 {
			at = len(routes)
		}
	}
	if at > firstBarrier || at > len(routes) {
		v.Conflict = "SNI position shadowed or unprovable"
	}
	return v, index
}
func (a *Adapter) Read(ctx context.Context, h string) (p.View, error) {
	_, rs, tag, e := a.load(ctx)
	if e != nil {
		return p.View{}, e
	}
	v, _ := inspect(rs, h, tag, a.Insert)
	return v, nil
}
func (a *Adapter) Write(ctx context.Context, c p.Change) p.Result {
	send, result := a.Prepare(ctx, c, false)
	if send == nil {
		return result
	}
	return send()
}
func (a *Adapter) Prepare(ctx context.Context, c p.Change, adopt bool) (func() p.Result, p.Result) {
	server, rs, tag, e := a.load(ctx)
	if e != nil {
		return nil, p.Result{Status: p.Rejected, Recovery: p.Retry, Reason: "preflight unavailable"}
	}
	if tag == "" {
		return nil, p.Result{Status: p.Rejected, Reason: "missing Caddy precondition"}
	}
	v, i := inspect(rs, c.Host, tag, a.Insert)
	if !reflect.DeepEqual(v, c.Before) || v.Conflict != "" {
		return nil, p.Result{Status: p.Rejected, Reason: "Caddy observation changed"}
	}
	id := c.ID
	if c.Want == nil {
		if i < 0 || id != v.Members[0].ID {
			return nil, p.Result{Status: p.Rejected, Reason: "SNI identity changed"}
		}
		rs = slices.Delete(rs, i, i+1)
	} else if i < 0 {
		if id != "" {
			return nil, p.Result{Status: p.Rejected}
		}
		id = "portolan-" + c.Proof
		at := a.Insert
		if at < 0 {
			at = len(rs)
		}
		rs = slices.Insert(rs, at, route(c.Host, c.Want.Data, id))
	} else {
		if v.Members[0].ID != id {
			return nil, p.Result{Status: p.Rejected}
		}
		rs[i]["handle"] = route(c.Host, c.Want.Data, id)["handle"]
		rs[i]["@id"] = raw(id)
	}
	server["routes"] = raw(rs)
	body := raw(server)
	return func() p.Result {
		res, e := a.request(ctx, "PATCH", body, tag)
		if e != nil {
			return p.Result{Status: p.Unknown, Reason: "Caddy response unavailable"}
		}
		defer res.Body.Close()
		if res.StatusCode/100 != 2 {
			return p.Result{Status: p.Rejected, Recovery: p.HTTPRecovery(res.StatusCode), Code: res.StatusCode, Reason: fmt.Sprintf("Caddy HTTP %d", res.StatusCode)}
		}
		return p.Result{Status: p.Written, ID: id}
	}, p.Result{}
}
func (a *Adapter) Binding() string { return a.Server + "|" + a.Listen + "|" + a.URL }

func (a *Adapter) Snapshot(ctx context.Context) (string, func(string) (p.View, error), error) {
	_, routes, tag, err := a.load(ctx)
	return "caddy/" + a.Identity, func(host string) (p.View, error) {
		v, _ := inspect(routes, host, tag, a.Insert)
		return v, nil
	}, err
}

func (a *Adapter) Connection() [32]byte {
	return p.Connection(a.URL, a.Server, a.Identity, a.Listen, a.Token, fmt.Sprint(a.Insert))
}
