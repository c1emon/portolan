package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	p "github.com/c1emon/portolan/internal/publication"
	"github.com/c1emon/portolan/internal/store"
)

func TestFileVersionsSurviveLostReplyAndRestart(t *testing.T) {
	var versions []uint64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var s p.Snapshot
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			t.Error(err)
		}
		versions = append(versions, s.Version)
		if len(versions) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "file.db")
	s := p.Snapshot{Source: "file", Synced: true, Format: p.IndependentFormat, Backends: []p.Backend{{Name: "local", Object: "local", Addresses: []string{"192.0.2.1"}}}}
	for i, ip := range []string{"192.0.2.1", "192.0.2.1", "192.0.2.2", "192.0.2.1"} {
		db, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		s.Backends[0].Addresses[0] = ip
		rep := Reporter{DB: db, URL: server.URL, HTTP: server.Client()}
		err = rep.Report(context.Background(), s)
		if closeErr := db.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		if (err != nil) != (i == 0) {
			t.Fatalf("report %d: %v", i, err)
		}
	}
	for i, want := range []uint64{1, 1, 2, 3} {
		if versions[i] != want {
			t.Fatalf("versions %v", versions)
		}
	}
}
