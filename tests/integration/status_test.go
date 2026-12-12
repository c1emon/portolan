package integration

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/c1emon/portolan/internal/controller"
)

func queryStatus(t *testing.T, api *controller.API, path, token string, code int) controller.Status {
	t.Helper()
	req := httptest.NewRequest("GET", "/status"+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	api.ServeHTTP(w, req)
	var result controller.Status
	if w.Code != code || code == 200 && json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatal(path, w.Code)
	}
	for _, secret := range []string{"admin-secret", `"Confirmation"`, "sensitive denial", "Proof", "Snapshot", "Attempt"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatal("unsafe status field")
		}
	}
	return result
}
func TestStatusReadOnly(t *testing.T) {
	l := setup(t)
	a := &counted{target: l.targets["edge"]}
	l.ad["edge"] = a
	api := &controller.API{Engine: l.engine}
	tokens := map[string]string{"admin-secret": "@admin", "source": "sea"}
	setTokens(l, api, tokens)
	get := func(path string) controller.Status { return queryStatus(t, api, path, "admin-secret", 200) }
	queryStatus(t, api, "", "", 401)
	queryStatus(t, api, "/targets", "source", 403)
	if get("").Overview.Result != "unknown" || (*get("/targets").Targets)[0].LastObservation != nil {
		t.Fatal("invented observation")
	}
	s := snap(1, route())
	l.accept(s)
	before := (*get("/sources").Sources)[0]
	writes := l.db.Stats().TxStats.Write
	l.accept(s)
	after := (*get("/sources").Sources)[0]
	if after.Version != 1 || !after.LastContact.After(*before.LastContact) {
		t.Fatal("heartbeat missing")
	}
	reads, scopes := a.reads, a.scopes
	get("")
	get("/targets")
	get("/failures")
	if a.reads != reads || a.scopes != scopes || a.writes != 0 || l.db.Stats().TxStats.Write != writes {
		t.Fatal("status side effects")
	}
	l.run()
	if (*get("/targets").Targets)[0].LastObservation == nil || get("").Overview.LastReconcile == nil {
		t.Fatal("missing observation")
	}
	l.restart()
	api.Engine = l.engine
	setTokens(l, api, tokens)
	row := (*get("/sources").Sources)[0]
	if row.Version != 1 || row.LastContact != nil || (*get("/targets").Targets)[0].LastObservation != nil {
		t.Fatal("invented restart time")
	}
}
func TestStatusCLI(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "portolan")
	if err := exec.Command("go", "build", "-o", bin, "../../cmd/portolan").Run(); err != nil {
		t.Fatal(err)
	}
	l := setup(t)
	a := &deniedTarget{target: l.targets["edge"], denied: true}
	l.ad["edge"] = a
	l.policy(edgeOnly)
	api := &controller.API{Engine: l.engine}
	setTokens(l, api, map[string]string{"admin-secret": "@admin", "source": "sea"})
	l.accept(snap(1, route()))
	l.run()
	srv := httptest.NewServer(api)
	defer srv.Close()
	t.Setenv("PORTOLAN_URL", srv.URL)
	t.Setenv("PORTOLAN_ADMIN_TOKEN", "admin-secret")
	for arg, field := range map[string]string{"": "AwaitingConfirmation", "sources": "LastContact", "targets": "ConsecutiveFailures", "failures": "repair_permission"} {
		out, err := exec.Command(bin, strings.Fields("status "+arg)...).CombinedOutput()
		if err != nil || !json.Valid(out) || !bytes.Contains(out, []byte(field)) || bytes.Contains(out, []byte("sensitive")) {
			t.Fatal(arg, err)
		}
	}
	t.Setenv("PORTOLAN_ADMIN_TOKEN", "source")
	if exec.Command(bin, "status").Run() == nil {
		t.Fatal("unauthorized status succeeded")
	}
}
