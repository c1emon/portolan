package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/c1emon/portolan/internal/controller"
	"github.com/c1emon/portolan/internal/plan"
	pub "github.com/c1emon/portolan/internal/publisher"
)

type preparedTarget struct {
	*target
	start, resume chan struct{}
}

func (a *preparedTarget) Prepare(ctx context.Context, ch pub.Change, _ bool) (func() pub.Result, pub.Result) {
	close(a.start)
	<-a.resume
	return func() pub.Result { return a.Write(ctx, ch) }, pub.Result{}
}
func TestRotationDuringPublisherPreflight(t *testing.T) {
	l := setup(t)
	l.policy(func(p *plan.Policy) { p.Mode = "manual" })
	l.accept(snap(1, route()))
	a := &preparedTarget{l.targets["edge"], make(chan struct{}), make(chan struct{})}
	l.ad["edge"] = a
	api := &controller.API{Engine: l.engine}
	setTokens(l, api, map[string]string{"caller": "@admin"})
	req := httptest.NewRequest("POST", "/apply", strings.NewReader(`{"Confirmation":"`+controller.Confirmation(l.step("edge", "SNI"))+`"}`))
	req.Header.Set("Authorization", "Bearer caller")
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); api.ServeHTTP(w, req) }()
	<-a.start
	setTokens(l, api, map[string]string{"caller": "sea"})
	close(a.resume)
	<-done
	if w.Code < 400 || a.writes != 0 || len(stateOf(t, l).Inventory) > 0 {
		t.Fatal(w.Code, a.writes)
	}
}

func TestExecutionReceipts(t *testing.T) {
	for _, tc := range []struct {
		status pub.Outcome
		code   int
	}{{pub.Rejected, 502}, {pub.Written, 503}, {pub.Unknown, 503}, {pub.Verified, 200}} {
		t.Run(string(tc.status), func(t *testing.T) {
			l := setup(t)
			l.policy(func(p *plan.Policy) { p.Mode = "manual" })
			l.accept(snap(1, route()))
			api := &controller.API{Engine: l.engine}
			setTokens(l, api, map[string]string{"caller": "@admin"})
			edge := l.targets["edge"]
			edge.fail = tc.status == pub.Rejected
			edge.pending = tc.status == pub.Written
			edge.unknown = tc.status == pub.Unknown
			edge.loseProof = edge.unknown
			req := httptest.NewRequest("POST", "/apply", strings.NewReader(`{"Confirmation":"`+controller.Confirmation(l.step("edge", "SNI"))+`"}`))
			req.Header.Set("Authorization", "Bearer caller")
			w := httptest.NewRecorder()
			api.ServeHTTP(w, req)
			var out controller.Output
			if w.Code != tc.code || json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Receipt == nil || out.Receipt.Result.Status != tc.status || edge.writes != 1 {
				t.Fatal(w.Code, edge.writes)
			}
		})
	}
}
func TestBackgroundReceipt(t *testing.T) {
	l := setup(t)
	l.accept(snap(1, route()))
	l.targets["edge"].fail = true
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)
	l.run()
	if !strings.Contains(buf.String(), "target=edge") || !strings.Contains(buf.String(), "not written") || strings.Contains(buf.String(), "simulated failure") || l.targets["internal"].writes != 2 {
		t.Fatal("missing sanitized failure or independent write")
	}
}
func TestManagementCLI(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "portolan")
	if output, err := exec.Command("go", "build", "-o", bin, "../../cmd/portolan").CombinedOutput(); err != nil {
		t.Fatalf("CLI build: %s", output)
	}
	t.Setenv("PORTOLAN_ADMIN_TOKEN", "admin-test")
	call := func(url, op, token, reason string, success bool) {
		t.Helper()
		t.Setenv("PORTOLAN_URL", url)
		out, err := exec.Command(bin, op, token).CombinedOutput()
		if (err == nil) != success || !bytes.Contains(out, []byte(reason)) || bytes.Contains(out, []byte("secret-proxy")) {
			t.Fatalf("%s: exit %v, expected %q, bytes %d", op, err, reason, len(out))
		}
	}
	for _, op := range []string{"apply", "adopt", "resolve-unowned"} {
		l := setup(t)
		l.policy(func(p *plan.Policy) { p.Targets = map[string]plan.Options{"edge": {}}; p.Mode = "manual" })
		l.accept(snap(1, route()))
		edge := l.targets["edge"]
		api := &controller.API{Engine: l.engine}
		setTokens(l, api, map[string]string{"admin-test": "@admin"})
		server := httptest.NewServer(api)
		defer server.Close()
		token := func() string { return controller.Confirmation(l.step("edge", "SNI")) }
		switch op {
		case "apply":
			edge.fail = true
			call(server.URL, op, token(), "not written", false)
			edge.fail = false
		case "adopt":
			edge.records[host] = []pub.Member{{ID: "manual", Value: *l.step("edge", "SNI").Want}}
		case "resolve-unowned":
			edge.unknown = true
			edge.loseProof = true
			call(server.URL, "apply", token(), "write unknown", false)
			l.accept(snap(2))
		}
		approved := token()
		call(server.URL, op, approved, "verified", true)
		call(server.URL, op, approved, "ownership conflict", false)
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{"Receipt":"secret-proxy"`)) }))
		defer bad.Close()
		call(bad.URL, op, approved, "invalid controller response", false)
	}
	l := aliasLab(t)
	l.ad["public"] = &lostDelete{target: l.targets["public"]}
	api := &controller.API{Engine: l.engine}
	setTokens(l, api, map[string]string{"admin-test": "@admin"})
	server := httptest.NewServer(api)
	defer server.Close()
	s := aliasDoc(t, 1, "")
	l.accept(s)
	l.run()
	marker := l.ad["internal"].(*markerTarget)
	marker.drop = true
	s.Version++
	s.Ready[0].CNAME = "next.example.org"
	l.accept(s)
	l.run()
	call(server.URL, "apply", controller.Confirmation(l.step("internal", "CNAME")), "confirm-update", true)
	marker.drop = false
	s.Version++
	s.Ready = nil
	l.accept(s)
	l.run()
	delete(l.targets["public"].records, aliasHost)
	approval := controller.Confirmation(l.step("public", "CNAME"))
	call(server.URL, "apply", approval, "confirm-delete", true)
	call(server.URL, "apply", approval, "ownership conflict", false)
}
