// Package cloudflare manages individual zone record IDs through Cloudflare's Go SDK.
package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	cf "github.com/cloudflare/cloudflare-go/v7"
	"github.com/cloudflare/cloudflare-go/v7/option"

	p "github.com/c1emon/portolan/internal/publisher"
)

type Adapter struct {
	connection   [32]byte
	Client       *cf.Client
	ZoneID, Zone string
}

func New(token, id, zone string) *Adapter {
	return &Adapter{p.Connection(id, zone, token), cf.NewClient(option.WithAPIToken(token), option.WithMaxRetries(0), option.WithRequestTimeout(15*time.Second)), id, zone}
}
func (a *Adapter) Types() []string { return []string{"A", "AAAA", "CNAME"} }
func (a *Adapter) Scope(ctx context.Context) (string, error) {
	var res struct {
		Success bool
		Result  struct {
			ID, Name string
			Account  struct{ ID string }
		}
	}
	e := a.Client.Get(ctx, "zones/"+a.ZoneID, nil, &res)
	if e != nil || !res.Success || res.Result.ID != a.ZoneID || res.Result.Name != a.Zone || res.Result.Account.ID == "" {
		return "", fmt.Errorf("Cloudflare zone identity unconfirmed")
	}
	return "cloudflare/" + res.Result.Account.ID + "/" + a.ZoneID, nil
}

type record struct {
	ID, Type, Name, Content, Comment string
	TTL                              int
	Proxied                          bool
}

func (a *Adapter) path() string { return "zones/" + a.ZoneID + "/dns_records" }
func (a *Adapter) Read(ctx context.Context, host string) (p.View, error) {
	var v p.View
	for page := 1; ; page++ {
		var res struct {
			Success bool
			Result  []record
			Info    struct {
				Pages int `json:"total_pages"`
			} `json:"result_info"`
		}
		e := a.Client.Get(ctx, a.path(), nil, &res, option.WithQuery("name", host), option.WithQuery("page", strconv.Itoa(page)), option.WithQuery("per_page", "100"))
		if e != nil || !res.Success {
			return v, fmt.Errorf("Cloudflare record list failed")
		}
		for _, r := range res.Result {
			if r.Name != host || r.ID == "" {
				return p.View{}, fmt.Errorf("unexpected Cloudflare record")
			}
			proof, _ := strings.CutPrefix(r.Comment, "portolan:")
			if !strings.HasPrefix(r.Comment, "portolan:") {
				proof = ""
			}
			v.Members = append(v.Members, p.Member{ID: r.ID, Proof: proof, Value: p.Value{Type: r.Type, Data: strings.TrimSuffix(r.Content, "."), TTL: r.TTL, Proxied: r.Proxied}})
		}
		if page >= res.Info.Pages {
			break
		}
	}
	slices.SortFunc(v.Members, func(a, b p.Member) int { return strings.Compare(a.ID, b.ID) })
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
	v, e := a.Read(ctx, c.Host)
	if e != nil {
		return nil, p.Result{Status: p.Rejected, Recovery: p.Retry, Reason: "preflight unavailable"}
	}
	if !reflect.DeepEqual(v, c.Before) {
		return nil, p.Result{Status: p.Rejected, Reason: "observation changed"}
	}
	path := a.path()
	method := http.MethodPost
	if c.ID != "" {
		path += "/" + c.ID
		method = http.MethodPatch
	}
	var body any
	if c.Want == nil {
		if c.ID == "" {
			return nil, p.Result{Status: p.Rejected, Reason: "missing record ID"}
		}
		method = http.MethodDelete
	} else {
		w := c.Want
		b := map[string]any{"type": w.Type, "name": c.Host, "content": w.Data, "ttl": w.TTL, "proxied": w.Proxied}
		if method == http.MethodPost {
			b["comment"] = "portolan:" + c.Proof
		}
		body = b
	}
	var res struct {
		Success bool
		Result  struct{ ID string }
	}
	return func() p.Result {
		e = a.Client.Execute(ctx, method, path, body, &res)
		if e != nil {
			var api *cf.Error
			if errors.As(e, &api) && api.StatusCode >= 400 && api.StatusCode < 500 {
				return p.Result{Status: p.Rejected, Recovery: p.HTTPRecovery(api.StatusCode), Code: api.StatusCode, Reason: fmt.Sprintf("Cloudflare HTTP %d", api.StatusCode)}
			}
			return p.Result{Status: p.Unknown, Reason: "Cloudflare response unavailable"}
		}
		if !res.Success || res.Result.ID == "" {
			return p.Result{Status: p.Unknown, Reason: "record receipt unavailable"}
		}
		if c.ID != "" && res.Result.ID != c.ID {
			return p.Result{Status: p.Conflict, Reason: "Cloudflare receipt ID changed"}
		}
		return p.Result{Status: p.Written, ID: res.Result.ID}
	}, p.Result{}
}

func (a *Adapter) Connection() [32]byte { return a.connection }
