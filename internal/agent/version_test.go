package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	p "github.com/c1emon/portolan/internal/publication"
	"github.com/c1emon/portolan/internal/store"
	bolt "go.etcd.io/bbolt"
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

func TestConfirmationUnknownUntilReceiptAndStableAcrossRestart(t *testing.T) {
	// Start with a legacy database, which only has the last version prepared for sending.
	path := filepath.Join(t.TempDir(), "source.db")
	open := func() store.DB {
		t.Helper()
		db, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	s := p.Snapshot{Source: "nacos", Version: 7, Synced: true, Format: p.IndependentFormat}
	db := open()
	s.Complete()
	if err := db.Save("snapshot", s); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var report p.Snapshot
		if err := json.NewDecoder(r.Body).Decode(&report); err != nil {
			t.Error(err)
			return
		}
		if report.Version == 8 {
			http.Error(w, "secret-proxy-response", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	rep := Reporter{DB: db, URL: server.URL, HTTP: server.Client()}
	check := func(attempt, confirmed uint64) {
		t.Helper()
		got, err := rep.State(s.Source)
		if err != nil || got != (ReportState{Attempted: attempt, Confirmed: confirmed}) {
			t.Fatalf("state = %+v, err = %v; want %d/%d", got, err, attempt, confirmed)
		}
	}
	check(7, 0)
	if v, err := rep.ReportVersion(t.Context(), s); v != 7 || err != nil {
		t.Fatalf("v7 replay = %d, %v", v, err)
	}
	check(7, 7)
	s.Backends = []p.Backend{{Name: "one", Object: "one", Addresses: []string{"192.0.2.1"}}}
	v, err := rep.ReportVersion(t.Context(), s)
	if v != 8 || err == nil || errors.Is(err, ErrNotAccepted) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("v8 unknown receipt = %d, %v", v, err)
	}
	check(8, 7)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	rep.DB = db
	check(8, 7)
	other := s
	other.Source = "file"
	if _, err := rep.State(other.Source); err == nil {
		t.Fatal("other source can see confirmation")
	}
	if v, err := rep.ReportVersion(t.Context(), other); v != 0 || !errors.Is(err, ErrNotAccepted) {
		t.Fatalf("other source using occupied database = %d, %v", v, err)
	}
	check(8, 7)
}

func TestConfirmationWriteFailureIsExplicitAndReplayable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nacos.db")
	s := p.Snapshot{Source: "nacos", Version: 8, Synced: true, Format: p.IndependentFormat}
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// A prepared snapshot can be replayed without writing it before the request.
	s.Complete()
	if err := db.Save("snapshot", s); err != nil {
		t.Fatal(err)
	}
	if err := db.Save("confirmedVersion", uint64(7)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	readonly, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	rep := Reporter{DB: store.DB{DB: readonly}, URL: server.URL, HTTP: server.Client()}
	v, err := rep.ReportVersion(t.Context(), s)
	if v != 8 || !errors.Is(err, ErrConfirmationPersistence) || errors.Is(err, ErrNotAccepted) {
		t.Fatalf("receipt with failed write = %d, %v", v, err)
	}
	if err := readonly.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rep.DB = db
	if st, err := rep.State(s.Source); err != nil || st != (ReportState{Attempted: 8, Confirmed: 7}) {
		t.Fatalf("restart = %+v, %v", st, err)
	}
	if v, err := rep.ReportVersion(t.Context(), s); v != 8 || err != nil {
		t.Fatalf("replay = %d, %v", v, err)
	}
	if st, err := rep.State(s.Source); err != nil || st != (ReportState{Attempted: 8, Confirmed: 8}) {
		t.Fatalf("after replay = %+v, %v", st, err)
	}
}
