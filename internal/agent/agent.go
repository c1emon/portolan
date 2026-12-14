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
	"regexp"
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

func (r Reporter) previous(source string, diskFormat *int) (p.Snapshot, error) {
	var last p.Snapshot
	if err := r.DB.Load("snapshot", &last); err != nil {
		return last, errors.New("cannot read persisted snapshot")
	}
	if diskFormat != nil {
		*diskFormat = last.Format
	}
	if last.Format == p.AliasDiskFormat {
		last.Format = p.IndependentFormat
	} else if last.HasAlias() {
		return last, errors.New("incompatible agent database")
	}
	if last.Source != "" && last.Source != source {
		return last, errors.New("agent database belongs to another source")
	}
	if !reflect.DeepEqual(last, p.Snapshot{}) && (last.Validate() != nil || last.Ready == nil || last.Waiting == nil || last.Backends == nil) {
		return last, errors.New("incompatible agent database")
	}
	return last, nil
}

func (r Reporter) State(source string) (ReportState, error) {
	last, err := r.previous(source, nil)
	if err != nil {
		return ReportState{}, err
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
	return r.ReportWithState(ctx, s, nil)
}

// ReportWithState atomically checkpoints provider state with the exact
// attempt, even when the semantic snapshot and version are unchanged.
func (r Reporter) ReportWithState(ctx context.Context, s p.Snapshot, checkpoint func(p.Snapshot) any) (uint64, error) {
	req, version, err := r.prepare(ctx, s, checkpoint)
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

var declarationError = regexp.MustCompile(`^invalid (Ready |independent )?declaration at index [0-9]{1,7}$`)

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
		reason := strings.TrimSpace(string(body))
		if declarationError.MatchString(reason) {
			return fmt.Errorf("%w: HTTP %d: %s", ErrNotAccepted, resp.StatusCode, reason)
		}
		switch reason {
		case "incomplete snapshot", "invalid pending reference", "duplicate backend identity", "invalid Waiting array", "invalid Ready array", "invalid Backends array", "unsupported snapshot format", "invalid snapshot fields", "snapshot format downgrade", "stale or conflicting snapshot", "invalid request", "source binding mismatch":
			return fmt.Errorf("%w: HTTP %d: %s", ErrNotAccepted, resp.StatusCode, reason)
		}
		return fmt.Errorf("%w: HTTP %d", ErrNotAccepted, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("snapshot receipt unknown: HTTP %d", resp.StatusCode)
	}
	return nil
}

func (r Reporter) prepare(ctx context.Context, s p.Snapshot, checkpoint func(p.Snapshot) any) (*http.Request, uint64, error) {
	var format int
	old, err := r.previous(s.Source, &format)
	if err != nil {
		return nil, 0, err
	}
	s.Complete()
	s.Version = old.Version
	if !reflect.DeepEqual(old, s) {
		s.Version++
		if e := s.Validate(); e != nil {
			return nil, 0, e
		}
	}
	if checkpoint != nil || old.Version != s.Version {
		disk := s
		if format == p.AliasDiskFormat || s.HasAlias() {
			disk.Format = p.AliasDiskFormat
		}
		records := map[string]any{"snapshot": disk}
		if checkpoint != nil {
			records["providerState"] = checkpoint(s)
		}
		if e := r.DB.SaveBatch(records); e != nil {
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
