package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/c1emon/portolan/internal/agent"
	"github.com/c1emon/portolan/internal/config"
	"github.com/c1emon/portolan/internal/publication"
	filesource "github.com/c1emon/portolan/internal/source/file"
	"github.com/c1emon/portolan/internal/source/nacos"
)

type nacosSource struct {
	reader *nacos.Reader

	state              agent.ReportState
	source, coordinate string
	interval           time.Duration
}

func prepareNacos(c config.Agent, rep agent.Reporter) (agentSource, error) {
	n := c.Nacos
	if n == nil || c.Path != "" || c.Namespaces != nil || c.GatewayBackends != nil || c.Kubeconfig != "" {
		return agentSource{}, errors.New("nacos provider requires its own connection and coordinates")
	}
	if c.CredentialRef == n.PasswordRef || c.CredentialRef == n.UsernameRef {
		return agentSource{}, errors.New("nacos and controller require independent credential references")
	}
	interval, err := c.PollInterval()
	if err != nil {
		return agentSource{}, err
	}
	username, err := config.Secret(n.UsernameRef)
	if err != nil {
		return agentSource{}, fmt.Errorf("nacos username: %w", err)
	}
	password, err := config.Secret(n.PasswordRef)
	if err != nil {
		return agentSource{}, fmt.Errorf("nacos password: %w", err)
	}
	reader, err := nacos.NewReader(n.URL, n.NamespaceID, n.GroupName, n.DataID, username, password)
	if err != nil {
		return agentSource{}, err
	}
	state, err := rep.State(c.Source)
	if err != nil {
		return agentSource{}, fmt.Errorf("load nacos report state: %w", err)
	}
	coordinate := "nacos/" + url.PathEscape(n.NamespaceID) + "/" + url.PathEscape(n.GroupName) + "/" + url.PathEscape(n.DataID)
	return agentSource{report: rep.ReportVersion, nacos: &nacosSource{reader: reader, state: state, source: c.Source, coordinate: coordinate, interval: interval}}, nil
}

type pollAttempt struct {
	round              uint64
	source, coordinate string
}

type pollOutcome struct {
	pollAttempt
	stage, result, reason string
	version               uint64
}

type pollDiagnostics struct {
	mu               sync.Mutex
	round, confirmed uint64
	valid            bool
	latest           pollOutcome
}

func (d *pollDiagnostics) restore(state agent.ReportState) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.confirmed = max(d.confirmed, state.Confirmed)
	d.valid = d.valid || state.Attempted != 0
}

func (d *pollDiagnostics) start(n *nacosSource) pollAttempt {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.round++
	return pollAttempt{round: d.round, source: n.source, coordinate: n.coordinate}
}

func (d *pollDiagnostics) observedValid() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.valid = true
}

func (d *pollDiagnostics) finish(a pollAttempt, stage, result, reason string, version uint64, received bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if received {
		d.confirmed = max(d.confirmed, version)
	}
	if a.round >= d.latest.round {
		d.latest = pollOutcome{a, stage, result, reason, version}
	}
	l := d.latest
	log.Printf("nacos time=%s source=%q coordinate=%q round=%d stage=%s result=%s reason=%q attempted_version=%d latest_round=%d latest_coordinate=%q latest_stage=%s latest_result=%s latest_reason=%q latest_attempted_version=%d valid_config=%t confirmed_version=%d", time.Now().UTC().Format(time.RFC3339Nano), a.source, a.coordinate, a.round, stage, result, reason, version, l.round, l.coordinate, l.stage, l.result, l.reason, l.version, d.valid, d.confirmed)
}

func (n *nacosSource) watch(ctx context.Context, d *pollDiagnostics, send func(publication.Snapshot, pollAttempt) error) error {
	ticker := time.NewTicker(n.interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		a := d.start(n)
		content, err := n.reader.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				d.canceled(ctx, a, "read")
				return ctx.Err()
			}
			d.finish(a, "read", "failed", err.Error(), 0, false)
		} else {
			s, err := filesource.Decode(strings.NewReader(content))
			if err != nil {
				d.finish(a, "validate", "failed", err.Error(), 0, false)
			} else {
				d.observedValid()
				s.Source, s.Path = n.source, n.coordinate
				if err := send(s, a); err != nil {
					d.canceled(ctx, a, "report")
					return err
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return ctx.Err()
}

func (d *pollDiagnostics) canceled(ctx context.Context, a pollAttempt, stage string) {
	if errors.Is(context.Cause(ctx), errSourceReplaced) {
		d.finish(a, stage, "superseded", errSourceReplaced.Error(), 0, false)
	}
}

func (d *pollDiagnostics) report(a pollAttempt, version uint64, err error) {
	result, reason := "confirmed", ""
	if err != nil {
		reason = err.Error()
		switch {
		case errors.Is(err, agent.ErrConfirmationPersistence):
			result = "confirmation_persistence_failed"
		case errors.Is(err, agent.ErrNotAccepted):
			result = "not_accepted"
		default:
			result = "receipt_unknown"
		}
	}
	d.finish(a, "report", result, reason, version, err == nil || errors.Is(err, agent.ErrConfirmationPersistence))
}
