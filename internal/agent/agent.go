package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"

	p "github.com/c1emon/portolan/internal/publication"
	"github.com/c1emon/portolan/internal/store"
)

// ErrUnauthorized indicates that the snapshot endpoint refused the report
// before accepting its version. A lost reply provides no such guarantee.
var ErrUnauthorized = errors.New("snapshot authorization rejected")

// ErrNotAccepted means no update was submitted or the endpoint explicitly rejected it.
// Transport errors (including a lost receipt) leave acceptance uncertain.
var ErrNotAccepted = errors.New("snapshot not accepted")

// ErrConfirmationPersistence means the Controller acknowledged this version but
// the local database could not record it. Retrying the same version is safe.
var ErrConfirmationPersistence = errors.New("snapshot acknowledged but confirmation persistence failed")

type Reporter struct {
	DB         store.DB
	URL, Token string
	HTTP       *http.Client
}

type ReportState struct {
	Attempted uint64 // Last snapshot saved for sending; zero if none.
	Confirmed uint64 // Last durably recorded 204; zero for a new or legacy database.
}

func (r Reporter) State(source string) (ReportState, error) {
	var last struct {
		Source  string
		Version uint64
	}
	if err := r.DB.Load("snapshot", &last); err != nil {
		return ReportState{}, errors.New("cannot read persisted snapshot")
	}
	if last.Source != "" && last.Source != source {
		return ReportState{}, errors.New("agent database belongs to another source")
	}
	st := ReportState{Attempted: last.Version}
	if err := r.DB.Load("confirmedVersion", &st.Confirmed); err != nil {
		return ReportState{}, errors.New("cannot read persisted confirmation")
	}
	if st.Confirmed > st.Attempted {
		return ReportState{}, errors.New("persisted confirmation newer than saved snapshot")
	}
	return st, nil
}

func (r Reporter) Report(ctx context.Context, s p.Snapshot) error {
	_, err := r.ReportVersion(ctx, s)
	return err
}

// ReportVersion returns the version saved for this attempt, even if no receipt arrives.
// The agent supervisor serializes reports for the database.
func (r Reporter) ReportVersion(ctx context.Context, s p.Snapshot) (uint64, error) {
	req, version, err := r.prepare(ctx, s)
	if err != nil {
		return version, fmt.Errorf("%w: %w", ErrNotAccepted, err)
	}
	resp, err := r.HTTP.Do(req)
	if err != nil {
		for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
			if errors.Is(err, cause) {
				return version, fmt.Errorf("snapshot receipt unknown: %w", cause)
			}
		}
		// Transport errors may contain URLs, request headers or proxy content.
		return version, errors.New("snapshot receipt unknown: transport failure")
	}
	defer resp.Body.Close()
	if err := receiptError(resp); err != nil {
		return version, err
	}
	var confirmed uint64
	if err := r.DB.Load("confirmedVersion", &confirmed); err != nil {
		return version, fmt.Errorf("%w: cannot read previous confirmation", ErrConfirmationPersistence)
	}
	if confirmed > version {
		return version, fmt.Errorf("%w: previous confirmation newer than saved snapshot", ErrConfirmationPersistence)
	}
	if version > confirmed {
		if err := r.DB.Save("confirmedVersion", version); err != nil {
			return version, fmt.Errorf("%w: cannot save confirmation", ErrConfirmationPersistence)
		}
	}
	return version, nil
}

func receiptError(resp *http.Response) error {
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("%w: %w: HTTP %d", ErrNotAccepted, ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		// A proxy may return arbitrary content. Only expose known contract errors.
		body, err := io.ReadAll(io.LimitReader(resp.Body, 256))
		if err != nil {
			return fmt.Errorf("%w: HTTP %d (unreadable rejection detail)", ErrNotAccepted, resp.StatusCode)
		}
		switch reason := strings.TrimSpace(string(body)); reason {
		case "snapshot format downgrade", "stale or conflicting snapshot", "invalid request", "source binding mismatch":
			return fmt.Errorf("%w: HTTP %d: %s", ErrNotAccepted, resp.StatusCode, reason)
		}
		return fmt.Errorf("%w: HTTP %d", ErrNotAccepted, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("snapshot receipt unknown: HTTP %d", resp.StatusCode)
	}
	return nil
}

func (r Reporter) prepare(ctx context.Context, s p.Snapshot) (*http.Request, uint64, error) {
	var old p.Snapshot
	if e := r.DB.Load("snapshot", &old); e != nil {
		return nil, 0, errors.New("cannot read persisted snapshot")
	}
	if old.Source != "" && old.Source != s.Source {
		return nil, 0, errors.New("agent database belongs to another source")
	}
	if s.Format == p.IndependentFormat && len(s.Backends) == 0 {
		s.Backends = nil // The optional field is omitted in persisted JSON.
	}
	s.Version = old.Version
	if !reflect.DeepEqual(old, s) {
		s.Version++
		if e := s.Validate(); e != nil {
			return nil, 0, e
		}
		if e := r.DB.Save("snapshot", s); e != nil {
			return nil, 0, errors.New("cannot save snapshot version")
		}
	}
	body, e := json.Marshal(s)
	if e != nil {
		return nil, s.Version, errors.New("cannot encode snapshot")
	}
	req, e := http.NewRequestWithContext(ctx, "POST", r.URL+"/snapshot", bytes.NewReader(body))
	if e != nil {
		return nil, s.Version, errors.New("invalid snapshot endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+r.Token)
	return req, s.Version, nil
}
