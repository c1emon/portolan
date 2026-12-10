// Package oxidns maintains one arbitrary-provider zone file. A TXT generation
// marker distinguishes an installed file from a loaded provider snapshot.
package oxidns

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"

	p "github.com/c1emon/portolan/internal/publisher"
)

type Runtime interface {
	Query(context.Context, string, string) ([]string, error)
	Reload(context.Context) (invalid bool, err error)
}
type Live struct {
	Resolver, URL, Token, Username string
	Client                         *http.Client
}

func (l Live) Query(ctx context.Context, h, t string) ([]string, error) {
	m := new(dns.Msg)
	m.SetQuestion(dns.Fqdn(h), dns.StringToType[t])
	client := dns.Client{Timeout: 4 * time.Second}
	r, _, e := client.ExchangeContext(ctx, m, l.Resolver)
	if e == nil && r.Truncated {
		client.Net = "tcp"
		r, _, e = client.ExchangeContext(ctx, m, l.Resolver)
	}
	if e != nil {
		return nil, e
	}
	if r.Rcode != dns.RcodeSuccess && r.Rcode != dns.RcodeNameError {
		return nil, fmt.Errorf("DNS rcode %d", r.Rcode)
	}
	var out []string
	for _, rr := range r.Answer {
		if !strings.EqualFold(rr.Header().Name, dns.Fqdn(h)) || rr.Header().Rrtype != dns.StringToType[t] {
			continue
		}
		switch x := rr.(type) {
		case *dns.A:
			out = append(out, x.A.String())
		case *dns.AAAA:
			out = append(out, x.AAAA.String())
		case *dns.CNAME:
			out = append(out, strings.ToLower(strings.TrimSuffix(x.Target, ".")))
		case *dns.TXT:
			out = append(out, strings.Join(x.Txt, ""))
		}
	}
	slices.Sort(out)
	return out, nil
}

type reloadState struct {
	Status    string
	Completed uint64 `json:"last_completed_ms"`
	Error     string `json:"last_error"`
}

func (l Live) request(ctx context.Context, method, path string) (*http.Response, error) {
	r, e := http.NewRequestWithContext(ctx, method, path, nil)
	if e != nil {
		return nil, e
	}
	if l.Username != "" {
		r.SetBasicAuth(l.Username, l.Token)
	} else if l.Token != "" {
		r.Header.Set("Authorization", "Bearer "+l.Token)
	}
	return l.Client.Do(r)
}
func (l Live) status(ctx context.Context) (reloadState, error) {
	var state reloadState
	res, e := l.request(ctx, "GET", l.URL+"/status")
	if e != nil {
		return state, e
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return state, fmt.Errorf("reload status HTTP %d", res.StatusCode)
	}
	e = json.NewDecoder(io.LimitReader(res.Body, 65536)).Decode(&state)
	return state, e
}
func (l Live) Idle(ctx context.Context) error {
	s, e := l.status(ctx)
	if e != nil {
		return e
	}
	switch s.Status {
	case "idle", "ok", "failed":
		return nil
	}
	return fmt.Errorf("reload status not idle")
}
func (l Live) Reload(ctx context.Context) (bool, error) {
	ctx, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	before, e := l.status(ctx)
	if e != nil {
		return false, e
	}
	if before.Status == "pending" || before.Status == "in_progress" {
		return false, fmt.Errorf("loader busy")
	}
	res, e := l.request(ctx, "POST", l.URL)
	if e != nil {
		return false, e
	}
	res.Body.Close()
	if res.StatusCode != 202 {
		return false, fmt.Errorf("reload HTTP %d", res.StatusCode)
	}
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-tick.C:
		}
		state, e := l.status(ctx)
		if e != nil {
			continue
		}
		if state.Completed <= before.Completed {
			continue
		}
		switch state.Status {
		case "ok":
			return false, nil
		case "failed":
			return strings.Contains(state.Error, "failed to parse arbitrary file"), fmt.Errorf("OxiDNS reported a failed reload")
		}
	}
}

type Adapter struct {
	File, Probe, IdentityName, Identity     string
	ManualZones, ManualHosts, ManualAliases []string
	Runtime                                 Runtime
	mu                                      sync.Mutex
}

func (a *Adapter) Types() []string { return []string{"A", "AAAA", "CNAME"} }
func (a *Adapter) Scope(ctx context.Context) (string, error) {
	vs, e := a.Runtime.Query(ctx, a.IdentityName, "TXT")
	if e != nil || len(vs) != 1 || vs[0] != a.Identity || a.Identity == "" {
		return "", fmt.Errorf("OxiDNS identity unconfirmed")
	}
	return "oxidns/" + a.Identity, nil
}

type row struct {
	host string
	m    p.Member
}

func parse(data []byte, manual bool, probe string) ([]row, string, error) {
	var rows []row
	gen := ""
	seen := map[string]bool{}
	scan := bufio.NewScanner(bytes.NewReader(data))
	for scan.Scan() {
		line, comment, _ := strings.Cut(scan.Text(), ";")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		rr, e := dns.NewRR(line)
		if e != nil || rr == nil || rr.Header().Class != dns.ClassINET {
			return nil, "", fmt.Errorf("invalid rule file")
		}
		h := strings.ToLower(strings.TrimSuffix(rr.Header().Name, "."))
		t := dns.TypeToString[rr.Header().Rrtype]
		v := p.Value{Type: t, TTL: int(rr.Header().Ttl)}
		switch r := rr.(type) {
		case *dns.A:
			v.Data = r.A.String()
		case *dns.AAAA:
			v.Data = r.AAAA.String()
		case *dns.CNAME:
			v.Data = strings.TrimSuffix(strings.ToLower(r.Target), ".")
		case *dns.TXT:
			if !manual && h == probe && len(r.Txt) == 1 && gen == "" {
				gen = r.Txt[0]
				continue
			}
			if !manual {
				return nil, "", fmt.Errorf("unexpected TXT")
			}
			v.Data = r.String()
		default:
			if !manual {
				return nil, "", fmt.Errorf("unsupported managed type")
			}
			v.Data = rr.String()
		}
		id, owned := strings.CutPrefix(strings.TrimSpace(comment), "portolan:")
		m := p.Member{ID: id, Value: v}
		if manual || !owned {
			m.ID = "manual:" + rr.String()
			m.ManualOnly = manual
		} else {
			m.Proof = id
		}
		if seen[m.ID] {
			return nil, "", fmt.Errorf("duplicate rule ID")
		}
		seen[m.ID] = true
		rows = append(rows, row{h, m})
	}
	return rows, gen, scan.Err()
}
func render(rows []row, probe, gen string) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s. 1 IN TXT %q\n", probe, gen)
	for _, r := range rows {
		v := r.m.Value
		data := v.Data
		if v.Type == "CNAME" {
			data += "."
		}
		fmt.Fprintf(&b, "%s. %d IN %s %s", r.host, v.TTL, v.Type, data)
		if r.m.Proof != "" {
			fmt.Fprintf(&b, " ; portolan:%s", r.m.Proof)
		}
		b.WriteByte('\n')
	}
	return b.Bytes()
}
func atomic(path string, data []byte) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".portolan-*")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	if _, e = f.Write(data); e == nil {
		e = f.Chmod(0644)
	}
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e == nil {
		e = os.Rename(f.Name(), path)
	}
	return e
}
func (a *Adapter) observe(ctx context.Context, h string) (p.View, []row, []byte, error) {
	var v p.View
	data, e := os.ReadFile(a.File)
	if e != nil {
		return v, nil, nil, e
	}
	rows, gen, e := parse(data, false, a.Probe)
	if e != nil {
		return v, nil, nil, e
	}
	v.Revision = gen
	live, e := a.Runtime.Query(ctx, a.Probe, "TXT")
	if e != nil {
		return v, nil, nil, e
	}
	v.Pending = len(rows) > 0 && gen == "" || gen != "" && !slices.Equal(live, []string{gen}) || gen == "" && len(live) > 0
	all := slices.Clone(rows)
	for _, f := range a.ManualZones {
		b, e := os.ReadFile(f)
		if e != nil {
			return v, nil, nil, e
		}
		rs, _, e := parse(b, true, "")
		if e != nil {
			return v, nil, nil, e
		}
		all = append(all, rs...)
	}
	for _, r := range all {
		if r.host == h {
			v.Members = append(v.Members, r.m)
		}
	}
	for _, files := range []struct {
		paths []string
		alias bool
	}{{a.ManualHosts, false}, {a.ManualAliases, true}} {
		for _, file := range files.paths {
			ms, e := manualRules(file, h, files.alias)
			if e != nil {
				return v, nil, nil, e
			}
			v.Members = append(v.Members, ms...)
		}
	}
	for _, external := range v.Members {
		if !external.ManualOnly {
			continue
		}
		for _, local := range rows {
			if local.host == h && (local.m.Type == external.Type || local.m.Type == "CNAME" || external.Type == "CNAME") {
				v.Conflict = "manual DNS rule still overlaps the managed file"
			}
		}
	}
	for _, t := range a.Types() {
		var want []string
		for _, m := range v.Members {
			if m.Type == t {
				want = append(want, m.Data)
			}
		}
		slices.Sort(want)
		got, e := a.Runtime.Query(ctx, h, t)
		if e != nil {
			return v, nil, nil, e
		}
		if len(want) > 0 && !slices.Equal(want, got) {
			v.Pending = true
		}
		if len(want) == 0 && len(got) > 0 && !v.Pending {
			for _, x := range got {
				v.Members = append(v.Members, p.Member{ID: "answer:" + t + ":" + x, ManualOnly: true, Value: p.Value{Type: t, Data: x}})
			}
		}
	}
	return v, rows, data, nil
}
func (a *Adapter) Read(ctx context.Context, h string) (p.View, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	v, _, _, e := a.observe(ctx, h)
	return v, e
}
func (a *Adapter) Write(ctx context.Context, c p.Change) p.Result {
	a.mu.Lock()
	defer a.mu.Unlock()
	if rt, ok := a.Runtime.(interface{ Idle(context.Context) error }); ok && rt.Idle(ctx) != nil {
		return p.Result{Status: p.Rejected, Reason: "reload in progress or status unavailable"}
	}
	v, rows, old, e := a.observe(ctx, c.Host)
	if e != nil || !reflect.DeepEqual(v, c.Before) {
		return p.Result{Status: p.Rejected, Reason: "OxiDNS observation changed"}
	}
	if c.Host == a.Probe || c.Host == a.IdentityName {
		return p.Result{Status: p.Rejected, Reason: "reserved probe name"}
	}
	// Preserve the last confirmed boot input even across interrupted reloads.
	backup := a.File + ".last-good"
	loaded, e := a.Runtime.Query(ctx, a.Probe, "TXT")
	if e != nil {
		return p.Result{Status: p.Rejected, Reason: "runtime generation unavailable"}
	}
	changed := false
	if v.Revision == "" && len(loaded) == 0 || slices.Equal(loaded, []string{v.Revision}) {
		if e = atomic(backup, old); e != nil {
			return p.Result{Status: p.Rejected, Reason: "cannot save last loaded rules"}
		}
	} else {
		good, e := os.ReadFile(backup)
		if e != nil {
			return p.Result{Status: p.Rejected, Reason: "last loaded rules unavailable"}
		}
		baseline, _, e := parse(good, false, a.Probe)
		if e != nil {
			return p.Result{Status: p.Rejected, Reason: "invalid last loaded rules"}
		}
		// Start from the last loaded rows. Replay only file edits still authorized
		// by the current plan, retaining the selected member for the edit below.
		var merged []row
		disk := map[string]row{}
		for _, r := range rows {
			disk[r.m.ID] = r
		}
		for _, prev := range baseline {
			next, exists := disk[prev.m.ID]
			want, ok := c.Approved[prev.m.ID]
			switch {
			case prev.m.ID == c.ID && exists:
				merged = append(merged, next)
			case ok && !exists && want == nil:
			case ok && exists && want != nil && *want == next.m.Value:
				merged = append(merged, next)
			default:
				merged = append(merged, prev)
			}
			delete(disk, prev.m.ID)
		}
		for _, r := range rows {
			if _, exists := disk[r.m.ID]; !exists {
				continue
			}
			want, ok := c.Approved[r.m.ID]
			if r.m.ID == c.ID || ok && want != nil && *want == r.m.Value {
				merged = append(merged, r)
			}
		}
		changed = !slices.Equal(merged, rows)
		rows = merged
	}
	idx := slices.IndexFunc(rows, func(r row) bool { return r.host == c.Host && r.m.ID == c.ID })
	id := c.ID
	if c.Want == nil {
		if idx >= 0 {
			rows = slices.Delete(rows, idx, idx+1)
			changed = true
		}
	} else if idx < 0 {
		if id != "" || c.Proof == "" {
			return p.Result{Status: p.Rejected, Reason: "rule identity changed"}
		}
		id = c.Proof
		rows = append(rows, row{c.Host, p.Member{ID: id, Proof: id, Value: *c.Want}})
		changed = true
	} else if rows[idx].m.Value != *c.Want {
		if rows[idx].m.Proof == "" {
			id = rand.Text()
			rows[idx].m.ID = id
			rows[idx].m.Proof = id
		}
		rows[idx].m.Value = *c.Want
		changed = true
	}
	if changed {
		gen := rand.Text()
		candidate := render(rows, a.Probe, gen)
		parsed, g, e := parse(candidate, false, a.Probe)
		if e != nil || g != gen || !reflect.DeepEqual(parsed, rows) && !(len(rows) == 0 && len(parsed) == 0) {
			return p.Result{Status: p.Rejected, Reason: "candidate validation failed"}
		}
		if e = atomic(a.File, candidate); e != nil {
			return p.Result{Status: p.Rejected, Reason: "file replacement failed"}
		}
	}
	invalid, e := a.Runtime.Reload(ctx)
	if e != nil {
		if invalid {
			good, err := os.ReadFile(backup)
			if err == nil {
				err = atomic(a.File, good)
			}
			if err == nil {
				_, err = a.Runtime.Reload(ctx)
			}
			if err == nil {
				_, gen, err2 := parse(good, false, a.Probe)
				got, err3 := a.Runtime.Query(ctx, a.Probe, "TXT")
				if err2 == nil && err3 == nil && (gen == "" && len(got) == 0 || slices.Equal(got, []string{gen})) {
					return p.Result{Status: p.Rejected, Reason: "candidate rejected; last loaded rules restored"}
				}
			}
			return p.Result{Status: p.Unknown, Reason: "rollback unconfirmed"}
		}
		return p.Result{Status: p.Written, ID: id, Reason: "file installed; reload unconfirmed"}
	}
	return p.Result{Status: p.Written, ID: id, Reason: "verify DNS answers and loaded generation"}
}
func (a *Adapter) Binding() string {
	key := filepath.Clean(a.File) + "|" + a.Probe + "|" + a.IdentityName
	if l, ok := a.Runtime.(Live); ok {
		key += "|" + l.URL + "|" + l.Resolver
	}
	return key
}

// PhysicalKeys rejects multiple writers of one file or reload endpoint even
// when two configured identity records have different names.
func (a *Adapter) PhysicalKeys(ctx context.Context) ([]string, error) {
	path, e := filepath.EvalSymlinks(a.File)
	if e != nil {
		return nil, e
	}
	path, e = filepath.Abs(path)
	if e != nil {
		return nil, e
	}
	info, e := os.Lstat(a.File)
	if e != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("expected dedicated regular rule file")
	}
	for _, files := range [][]string{a.ManualZones, a.ManualHosts, a.ManualAliases} {
		for _, file := range files {
			manual, e := os.Stat(file)
			if e != nil {
				return nil, e
			}
			if os.SameFile(info, manual) {
				return nil, fmt.Errorf("managed file overlaps manual rules")
			}
			resolved, e := filepath.EvalSymlinks(file)
			if e != nil {
				return nil, e
			}
			abs, e := filepath.Abs(resolved)
			if e != nil || abs == path+".last-good" {
				return nil, fmt.Errorf("backup overlaps manual rules")
			}
		}
	}
	keys := []string{"oxidns/file/" + path}
	if l, ok := a.Runtime.(Live); ok {
		u, e := url.Parse(l.URL)
		if e != nil {
			return nil, e
		}
		port := u.Port()
		if port == "" {
			if u.Scheme == "https" {
				port = "443"
			} else {
				port = "80"
			}
		}
		ips, e := net.DefaultResolver.LookupHost(ctx, u.Hostname())
		if e != nil {
			return nil, e
		}
		for _, ip := range ips {
			keys = append(keys, "oxidns/reload/"+net.JoinHostPort(ip, port))
		}
	}
	return keys, nil
}
