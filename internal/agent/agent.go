package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"

	p "github.com/c1emon/portolan/internal/publication"
	"github.com/c1emon/portolan/internal/store"
)

type Reporter struct {
	DB         store.DB
	URL, Token string
	HTTP       *http.Client
}

func (r Reporter) Report(ctx context.Context, s p.Snapshot) error {
	var old p.Snapshot
	if e := r.DB.Load("snapshot", &old); e != nil {
		return e
	}
	if old.Source != "" && old.Source != s.Source {
		return fmt.Errorf("agent database belongs to another source")
	}
	s.Version = old.Version
	if !reflect.DeepEqual(old, s) {
		s.Version++
		if e := s.Validate(); e != nil {
			return e
		}
		if e := r.DB.Save("snapshot", s); e != nil {
			return e
		}
	}
	body, e := json.Marshal(s)
	if e != nil {
		return e
	}
	req, e := http.NewRequestWithContext(ctx, "POST", r.URL+"/snapshot", bytes.NewReader(body))
	if e != nil {
		return e
	}
	req.Header.Set("Authorization", "Bearer "+r.Token)
	resp, e := r.HTTP.Do(req)
	if e != nil {
		return e
	}
	defer resp.Body.Close()
	if resp.StatusCode != 204 {
		return fmt.Errorf("snapshot HTTP %d", resp.StatusCode)
	}
	return nil
}
