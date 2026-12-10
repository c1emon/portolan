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

type Reporter struct {
	DB         store.DB
	URL, Token string
	HTTP       *http.Client
}

func (r Reporter) Report(ctx context.Context, s p.Snapshot) error {
	req, err := r.prepare(ctx, s)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotAccepted, err)
	}
	resp, e := r.HTTP.Do(req)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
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
	if resp.StatusCode != 204 {
		return fmt.Errorf("snapshot HTTP %d", resp.StatusCode)
	}
	return nil
}

func (r Reporter) prepare(ctx context.Context, s p.Snapshot) (*http.Request, error) {
	var old p.Snapshot
	if e := r.DB.Load("snapshot", &old); e != nil {
		return nil, e
	}
	if old.Source != "" && old.Source != s.Source {
		return nil, fmt.Errorf("agent database belongs to another source")
	}
	if s.Format == p.IndependentFormat && len(s.Backends) == 0 {
		s.Backends = nil // The optional field is omitted in persisted JSON.
	}
	s.Version = old.Version
	if !reflect.DeepEqual(old, s) {
		s.Version++
		if e := s.Validate(); e != nil {
			return nil, e
		}
		if e := r.DB.Save("snapshot", s); e != nil {
			return nil, e
		}
	}
	body, e := json.Marshal(s)
	if e != nil {
		return nil, e
	}
	req, e := http.NewRequestWithContext(ctx, "POST", r.URL+"/snapshot", bytes.NewReader(body))
	if e != nil {
		return nil, e
	}
	req.Header.Set("Authorization", "Bearer "+r.Token)
	return req, nil
}
