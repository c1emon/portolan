package controller

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/c1emon/portolan/internal/plan"
	p "github.com/c1emon/portolan/internal/publication"
	pub "github.com/c1emon/portolan/internal/publisher"
	"github.com/c1emon/portolan/internal/store"
)

type Source struct {
	Candidates     p.Declarations `json:",omitempty"`
	AwaitingReplay bool
	Snapshot       p.Snapshot
	Active         p.Declarations
	Backends       map[string]p.Backend
	Issues         []string
}
type State struct {
	Format           int
	Grants           map[string]Grant
	Provisional      map[string]bool
	Resolutions      map[string]string
	Sources          map[string]Source
	Inventory        map[string]plan.Item
	Owners, Scopes   map[string]string
	PreviousOwners   map[string]string
	Bindings         map[string]string
	EntranceBindings map[string]string
	Migrations       map[string][]plan.Item
}
type Engine struct {
	mu              sync.Mutex
	busy            map[string]bool
	epoch           map[string]uint64
	beforeSend      func()
	health          *monitor
	connections     map[string]pub.Adapter
	contacts        map[string]time.Time
	summary         Overview
	problems        map[string]Failure
	candidate       *faultKey
	resolutionHints map[string][32]byte
	awaiting        map[string]bool
	tokens          map[string]string
	revision        uint64
	inputs          uint64
	configRevision  uint64
	db              store.DB
	state           State
	platform        plan.Platform
	adapters        map[string]pub.Adapter
	storageErr      error
}

func Open(db store.DB) (*Engine, error) {
	c := &Engine{contacts: map[string]time.Time{}, health: newMonitor(), busy: map[string]bool{}, epoch: map[string]uint64{}, db: db, state: State{PreviousOwners: map[string]string{}, Sources: map[string]Source{}, Inventory: map[string]plan.Item{}, Owners: map[string]string{}, Scopes: map[string]string{}, Bindings: map[string]string{}, Migrations: map[string][]plan.Item{}}}
	if err := db.Load("controller", &c.state); err != nil {
		return nil, err
	}
	if err := c.state.checkRetiredTargets(); err != nil {
		return nil, err
	}
	if c.state.Format != p.AliasDiskFormat && c.state.Format != p.IndependentFormat && (len(c.state.Sources)+len(c.state.Inventory)+len(c.state.Owners)+len(c.state.Migrations) > 0 || c.state.Format != 0) {
		return nil, fmt.Errorf("incompatible controller database: missing publication authorization")
	}
	if c.state.Format == p.AliasDiskFormat && len(c.state.Sources) == 0 {
		return nil, fmt.Errorf("missing stored alias source history")
	}
	for id, src := range c.state.Sources {
		if src.Snapshot.Source != id {
			return nil, fmt.Errorf("stored source mismatch")
		}
		s := src.Snapshot
		if s.HasAlias() && c.state.Format != p.AliasDiskFormat {
			return nil, fmt.Errorf("missing alias format")
		}
		for _, d := range src.Candidates {
			if !d.InheritRoute || !slices.ContainsFunc(s.Ready, func(v p.Declaration) bool { return reflect.DeepEqual(v, d) }) {
				return nil, fmt.Errorf("invalid stored alias candidate")
			}
		}
		for _, d := range src.Active {
			if !d.ValidAlias() || d.CNAME != "" && (c.state.Format != p.AliasDiskFormat || d.Port != 0 || d.Addresses != nil || d.EntranceID != "" || d.Path != "") {
				return nil, fmt.Errorf("invalid stored declaration")
			}
		}
		if s.Ready == nil || s.Waiting == nil || s.Backends == nil || s.Validate() != nil {
			return nil, fmt.Errorf("incompatible stored snapshot")
		}
	}
	if len(c.state.Inventory) > 0 && len(c.state.Grants) == 0 {
		return nil, fmt.Errorf("incompatible inventory: missing authorization")
	}
	for _, item := range c.state.Inventory {
		if len(item.Replacements) > 0 {
			if item.Type != "SNI" || c.state.Format != p.AliasDiskFormat {
				return nil, fmt.Errorf("invalid stored SNI replacement")
			}
			for _, ref := range item.Replacements {
				if ref.Version == "" || c.state.validateAliasRef(item, ref) != nil {
					return nil, fmt.Errorf("invalid stored replacement reference")
				}
			}
		}
		if len(item.Refs) == 0 {
			return nil, fmt.Errorf("incompatible inventory: missing references")
		}
		for _, r := range item.Refs {
			if err := c.state.validateAliasRef(item, r); err != nil {
				return nil, err
			}
			if r.Version == "" {
				return nil, fmt.Errorf("incompatible inventory: unversioned reference")
			}
		}
	}
	for _, group := range c.state.Migrations {
		for _, item := range group {
			for _, r := range item.Refs {
				if err := c.state.validateAliasRef(item, r); err != nil {
					return nil, err
				}
			}
		}
	}
	if c.state.Provisional == nil {
		c.state.Provisional = map[string]bool{}
	}
	if c.state.Resolutions == nil {
		c.state.Resolutions = map[string]string{}
	}
	if c.state.Format == 0 {
		c.state.Format = p.IndependentFormat
	}
	return c, nil
}

func (s State) retiredTarget(id string) bool {
	return strings.HasPrefix(s.Bindings[id], "oxidns|") || strings.HasPrefix(s.Scopes[id], "oxidns/")
}

// Check before any target probes or reconciliation. Preserve idle bindings
// so that a new publisher cannot inherit the old target ID.
func (s State) checkRetiredTargets() error {
	check := func(id string) error {
		if s.retiredTarget(id) {
			return fmt.Errorf("removed oxidns target %q has unfinished work: use the previous version to verify ownership and retire it before upgrading", id)
		}
		return nil
	}
	for _, item := range s.Inventory {
		if err := check(item.Target); err != nil {
			return err
		}
	}
	for group, items := range s.Migrations {
		id, _, _ := strings.Cut(group, "/")
		if err := check(id); err != nil {
			return err
		}
		for _, item := range items {
			if err := check(item.Target); err != nil {
				return err
			}
		}
	}
	return nil
}
func (c *Engine) save() error {
	if c.storageErr == nil {
		if c.state.reconcileOwnership(c.platform) {
			c.inputs++
		}
		c.revision++
		c.storageErr = c.db.Save("controller", c.state)
	}
	return c.storageErr
}
func (c *Engine) Accept(identity string, s p.Snapshot) error {
	return c.accept(context.Background(), identity, s)
}
func (c *Engine) accept(ctx context.Context, identity string, s p.Snapshot) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.storageErr != nil {
		return c.storageErr
	}
	if !c.allowed(ctx) {
		return errRevoked
	}
	if identity != s.Source {
		return fmt.Errorf("source binding mismatch")
	}
	if e := s.Validate(); e != nil {
		return e
	}
	if s.Ready == nil || s.Backends == nil || s.Waiting == nil {
		return fmt.Errorf("incomplete snapshot arrays")
	}
	s.Ready = slices.Clone(s.Ready)
	s.Waiting = slices.Clone(s.Waiting)
	s.Backends = slices.Clone(s.Backends)
	for n, b := range s.Backends {
		s.Backends[n].Addresses = slices.Clone(b.Addresses)
	}
	old := c.state.Sources[identity]
	if s.Version <= old.Snapshot.Version {
		if !reflect.DeepEqual(s, old.Snapshot) {
			return fmt.Errorf("stale or conflicting snapshot")
		}
		if !old.AwaitingReplay {
			c.contacts[identity] = c.health.now().UTC()
			return nil
		}
	}

	next := c.state
	next.Sources = maps.Clone(next.Sources)
	if s.HasAlias() {
		next.Format = p.AliasDiskFormat
	}
	next.Sources[identity] = accepted(c.platform, old, s)
	err := c.commit(next, c.platform)
	if err == nil {
		c.contacts[identity] = c.health.now().UTC()
	}
	return err
}
func waiting(s p.Snapshot, d p.Declaration) bool {
	return slices.ContainsFunc(s.Waiting, func(w p.Pending) bool {
		return w.Parent == d.Parent && w.Object == d.Object && (w.Host == "" || w.Host == d.Host)
	})
}

// Never hold the commit lock during remote observation. Retry with a
// coherent generation when a configuration or a snapshot overtakes us.
func (c *Engine) calculate(ctx context.Context) plan.Report {
	for {
		c.syncRound(ctx)
		rev := c.revision
		gen := c.configRevision
		view := Engine{health: c.health, epoch: maps.Clone(c.epoch), busy: maps.Clone(c.busy), state: c.state, platform: c.platform, adapters: c.adapters, storageErr: c.storageErr}
		view.state.Inventory = maps.Clone(c.state.Inventory)
		view.state.Owners = maps.Clone(c.state.Owners)
		view.state.Sources = maps.Clone(c.state.Sources)
		c.mu.Unlock()
		r := view.observe(ctx)
		c.mu.Lock()
		if gen != c.configRevision {
			if cache, _ := ctx.Value(roundKey{}).(*round); cache != nil {
				clear(cache.targets)
			}
		}
		if rev == c.revision || ctx.Err() != nil {
			return r
		}
	}
}
func (c *Engine) observe(ctx context.Context) plan.Report {
	if c.storageErr != nil {
		return plan.Report{Issues: []string{"persistent state unavailable"}}
	}
	in := c.planningInput()
	return c.observeTargets(ctx, in)
}
func (c *Engine) planningInput() plan.Input {
	in := plan.Input{Platform: c.platform, Scopes: c.state.Scopes, Inventory: c.state.Inventory, Owners: c.state.Owners, Transfers: c.state.PreviousOwners, Views: map[string]pub.View{}, Errors: map[string]string{}, Waiting: map[plan.Association]bool{}, PendingBackends: map[plan.Association]string{}}
	for src, v := range c.state.Sources {
		for _, d := range v.Active {
			cl, err := c.resolvedClaim(src, d)
			cl.Version = c.state.Grants[grantKey(src, d.Ref)].Version
			if err != nil && err != plan.ErrDomainDenied {
				in.PendingBackends[plan.Association{Source: src, Ref: d.Ref}] = err.Error()
			}
			in.Claims = append(in.Claims, cl)
			if waiting(v.Snapshot, d) {
				in.Waiting[plan.Association{Source: src, Ref: d.Ref}] = true
			}
		}
	}
	return in
}
func (c *Engine) observeTargets(ctx context.Context, in plan.Input) plan.Report {
	names := map[string][2]string{}
	add := func(t, h string) { names[plan.Group(t, h)] = [2]string{t, h} }
	for _, cl := range in.Claims {
		if n, e := c.platform.Select(cl); e == nil {
			for t := range c.platform.Policies[n].Targets {
				add(t, cl.Host)
			}
		}
	}
	for _, i := range c.state.Inventory {
		add(i.Target, i.Host)
	}
	// Permission denial suppresses only automatic probes of this name.
	// Explicit plans still require live observations for a new approval.
	var extra map[string]bool
	deferred := map[string]bool{}
	if cache, _ := ctx.Value(roundKey{}).(*round); cache != nil && cache.automatic {
		extra = c.extraReads(cache.only, in)
		for _, item := range c.state.Inventory {
			if item.Last.Recovery != pub.Permission || cache.only != "" && cache.only != item.Target {
				continue
			}
			k := keyFor(item.Target, item.Host, "permission", c.adapters[item.Target])
			c.health.Lock()
			now := c.health.now()
			if now.Before(c.health.permissionChecks[k]) {
				deferred[plan.Group(item.Target, item.Host)] = true
			}
			c.health.Unlock()
		}
	}
	read := func(g string, n [2]string) {
		if deferred[g] {
			in.Errors[g] = "waiting for write permission"
			return
		}
		if cache, _ := ctx.Value(roundKey{}).(*round); cache != nil && cache.only != "" && cache.only != n[0] && !cache.entrances[n[0]] && !extra[g] {
			in.Errors[g] = "awaiting observation"
			return
		}
		if c.busy[c.state.Scopes[n[0]]] {
			in.Errors[g] = "operation in progress"
			return
		}
		a := c.adapters[n[0]]
		if a == nil {
			in.Errors[g] = "target unavailable"
			return
		}
		if cache, _ := ctx.Value(roundKey{}).(*round); cache != nil && cache.local {
			o := cache.targets[n[0]]
			if o == nil || o.err != nil || o.scope != c.state.Scopes[n[0]] || o.connection != keyFor(n[0], "", "", a).connection || cache.epochs[n[0]] != c.epoch[n[0]] {
				in.Errors[g] = "awaiting current observation"
				return
			}
			v, ok := o.views[n[1]]
			if !ok || o.errors[n[1]] != nil {
				in.Errors[g] = "observation unavailable"
				return
			}
			in.Views[g] = v
			return
		}
		gate := c.health.gate(c.state.Scopes[n[0]])
		gate.RLock()
		o := c.health.observe(ctx, n[0], a, c.state.Scopes[n[0]])
		scope, e := o.scope, o.err
		if e != nil || scope != c.state.Scopes[n[0]] {
			gate.RUnlock()
			in.Errors[g] = "target identity unconfirmed"
			if e != nil && c.platform.Targets[n[0]].Type == "rfc2136" {
				in.Errors[g] += ": " + e.Error()
			}
			return
		}
		v, e := o.get(n[1])
		gate.RUnlock()
		if e != nil {
			in.Errors[g] = e.Error()
			return
		}
		in.Views[g] = v
	}

	for g, n := range names {
		read(g, n)
	}
	report := plan.Build(in)
	// Follow only paths needed by this worker. A remote value can reveal
	// another managed hop, so expand until no new reads are requested.
	if cache, _ := ctx.Value(roundKey{}).(*round); cache != nil && cache.only != "" && !cache.local {
		for {
			added := false
			for _, step := range report.Steps {
				if step.Target != cache.only {
					continue
				}
				for _, g := range step.CNAMEChecks {
					if extra[g] || names[g][0] == cache.only {
						continue
					}
					extra[g] = true
					delete(in.Errors, g)
					read(g, names[g])
					added = true
				}
			}
			if !added {
				break
			}
			report = plan.Build(in)
		}
	}

	for source, state := range c.state.Sources {
		report.Issues = append(report.Issues, state.Issues...)
		for _, d := range state.Candidates {
			report.Issues = append(report.Issues, fmt.Sprintf("%s %s waiting for backend authorization of %s", source, d.Host, d.CNAME))
		}
		for _, backend := range state.Backends {
			if backend.Reason != "" && backendAuthorized(c.platform, source, backend) {
				report.Issues = append(report.Issues, fmt.Sprintf("%s backend %s: %s", source, backend.Name, backend.Reason))
			}
		}
		for _, w := range state.Snapshot.Waiting {
			report.Issues = append(report.Issues, fmt.Sprintf("%s %s %s %s: %s", source, w.Object, w.Parent, w.Host, w.Reason))
		}
	}
	slices.Sort(report.Issues)
	// A frozen declaration can be rejected both at intake and at plan time.
	report.Issues = slices.Compact(report.Issues)
	for n, step := range report.Steps {
		if !dependencies(step, report) && step.Reason == "" {
			report.Steps[n].Reason = "waiting for verified entrance " + step.DependsOn
		}
	}
	for n, s := range report.Steps {
		if s.DependsOn != "" && s.Want != nil {
			for _, d := range report.Steps {
				if d.Target == s.DependsOn && d.Host == s.Host {
					report.Steps[n].PolicyDigest += memberConfirmation(d)
				}
			}
		}
	}
	c.recovery(&report)
	c.protectDependencies(&report)
	bindDNSRemovals(&report)
	groupConfirmations(&report)
	return report
}
func (c *Engine) Plan(ctx context.Context) plan.Report {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.calculate(newRound(ctx))
	c.trackResolutionHints(r)
	return r
}

// A hint only scopes an early identity retry. The current live plan must
// independently authorize the operation, even with a matching hint.
func (c *Engine) trackResolutionHints(r plan.Report) {
	if c.resolutionHints == nil {
		c.resolutionHints = map[string][32]byte{}
	}
	for key := range c.resolutionHints {
		if !c.state.Inventory[key].UnprovenCreate() {
			delete(c.resolutionHints, key)
		}
	}
	for _, s := range r.Steps {
		if s.Action == "resolve-unowned" {
			c.resolutionHints[s.Key()] = sha256.Sum256([]byte(Confirmation(s)))
		}
	}

}
func Confirmation(s plan.Step) string {
	if s.RRset != "" {
		return s.GroupToken
	}
	return memberConfirmation(s)
}
func memberConfirmation(s plan.Step) string {
	i := s.Item
	i.Action = s.Action
	if s.Action == "adopt" {
		i.RemoteID = s.MemberID
	}
	i.Observed = s.Seen
	i.ObservedAt = time.Time{}
	i.Last = pub.Result{}
	if s.Scope != "" || s.PolicyDigest != "" {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(s.Scope+"\x00"+s.PolicyDigest+i.Confirmation())))
	}
	return i.Confirmation()
}
func (c *Engine) Transfer(ctx context.Context, entry, from, to string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.allowed(ctx) {
		return errRevoked
	}
	owner := c.state.Owners[entry]
	if c.state.Provisional[entry] {
		return fmt.Errorf("ownership pending")
	}
	if from == to || from == "" || to == "" || owner != "" && owner != from {
		return fmt.Errorf("source ownership changed")
	}
	if owner == "" {
		hasInventory, fromTracked := false, false
		for _, item := range c.state.Inventory {
			for _, ref := range item.Refs {
				if ref.Entrance(item.Host) == entry {
					hasInventory = true
					fromTracked = fromTracked || ref.Source == from
				}
			}
		}
		if hasInventory && !fromTracked {
			return fmt.Errorf("old source does not own the tracked publication")
		}
		if !hasInventory {
			if _, err := c.transferReferences(entry, from, false); err != nil {
				return err
			}
		}
	}
	replacement, err := c.transferReferences(entry, to, true)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(replacement, func(ref plan.Reference) bool { return ref.RequireBackend }) {
		rev := c.revision
		r := c.calculate(newRound(ctx))
		if rev != c.revision || !c.allowed(ctx) {
			return fmt.Errorf("transfer state changed")
		}
		for _, ref := range replacement {
			if ref.RequireBackend {
				for id := range c.platform.Policies[ref.Policy].Targets {
					for _, dep := range c.aliasChecks(ref, id) {
						if _, ok := c.evidence(r, ref, dep); !ok {
							return fmt.Errorf("destination dependency unavailable")
						}
					}
				}
			}
		}
	}
	// Transfer cleanup authority for previously selected targets too. The
	// destination can withdraw before its first reconcile or after restart.
	replaceRefs := func(item plan.Item) plan.Item {
		// Preserve replacement obligations even when the recipient uses a
		// backend policy. evolve will drop them if it keeps the same entrance.
		if item.Type == "SNI" {
			transferGuard := slices.ContainsFunc(item.Replacements, func(r plan.Reference) bool { return r.Entrance(item.Host) == entry }) ||
				slices.ContainsFunc(item.Refs, func(r plan.Reference) bool { return r.Entrance(item.Host) == entry && r.InheritRoute })
			if transferGuard {
				item.Replacements = slices.DeleteFunc(slices.Clone(item.Replacements), func(r plan.Reference) bool { return r.Entrance(item.Host) == entry })
				item.Replacements = append(item.Replacements, replacement...)
			}
		}
		var keep []plan.Reference
		for _, ref := range item.Refs {
			if ref.Entrance(item.Host) != entry {
				keep = append(keep, ref)
			}
		}
		if len(keep) != len(item.Refs) {
			item.Refs = append(keep, replacement...)
		}
		return item
	}
	next := c.state
	next.Inventory = maps.Clone(next.Inventory)
	next.Migrations = maps.Clone(next.Migrations)
	next.Owners = maps.Clone(next.Owners)
	next.PreviousOwners = maps.Clone(next.PreviousOwners)
	for key, item := range next.Inventory {
		next.Inventory[key] = replaceRefs(item)
	}
	for key, orig := range next.Migrations {
		items := slices.Clone(orig)
		next.Migrations[key] = items
		for i, item := range items {
			items[i] = replaceRefs(item)
		}
	}
	next.PreviousOwners[entry] = from
	next.Owners[entry] = to
	return c.commit(next, c.platform)
}

func (c *Engine) transferReferences(entry, source string, requireReady bool) ([]plan.Reference, error) {
	state := c.state.Sources[source]
	var refs []plan.Reference
	for _, d := range state.Active {
		claim, resolveErr := c.resolvedClaim(source, d)
		if plan.Logical(claim) != entry {
			continue
		}
		if resolveErr != nil {
			return nil, resolveErr
		}
		if requireReady {
			if waiting(state.Snapshot, d) {
				return nil, fmt.Errorf("destination source association awaiting confirmation")
			}
			if !slices.ContainsFunc(state.Snapshot.Ready, func(v p.Declaration) bool { return reflect.DeepEqual(v, d) }) {
				return nil, fmt.Errorf("destination declaration rejected in latest snapshot")
			}
		}
		policy, err := c.platform.Select(claim)
		if err != nil {
			return nil, err
		}
		intents, err := c.platform.Resolve(claim, policy)
		if err != nil {
			return nil, err
		}
		if requireReady && d.CNAME != "" {
			for _, i := range intents {
				if i.Type == "CNAME" && c.platform.DirectDNS(i.Target, i.Host) != i.Target {
					return nil, fmt.Errorf("destination alias outside authoritative scope")
				}
			}
		}
		if len(intents) == 0 {
			return nil, fmt.Errorf("transfer policy has no active targets")
		}
		refs = append(refs, c.platform.Reference(claim, policy))
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("no authorized declaration for source %s", source)
	}
	return refs, nil
}
func (c *Engine) Adopt(ctx context.Context, token string) error {
	return c.adopt(ctx, token, new(plan.Receipt))
}
func (c *Engine) adopt(ctx context.Context, token string, selected *plan.Receipt) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.calculate(ctx)
	if !c.allowed(ctx) {
		return errRevoked
	}
	for _, s := range r.Steps {
		if s.Action != "adopt" || s.MemberID == "" || s.Want == nil || Confirmation(s) != token {
			continue
		}
		*selected = *receipt(s, pub.Result{Status: pub.Verified})
		if !dependencies(s, r) {
			return fmt.Errorf("adoption dependency unverified")
		}
		if c.platform.Targets[s.Target].Type == "rfc2136" {
			if err := c.settle(r); err != nil {
				return err
			}
			result, err := c.mutateDNS(ctx, s, r)
			if err != nil {
				return err
			}

			if result.Status != pub.Verified {
				return executionError{receipt(s, result)}
			}
			return nil
		}
		i := s.Item
		i.RemoteID = s.MemberID
		i.Proof = ""
		i.Action = "adopt"
		for _, m := range s.Seen.Members {
			if m.ID == s.MemberID {
				i.Proof = m.Proof
				i.Confirmed = &m.Value
				i.Last = pub.Result{Status: pub.Verified, ID: m.ID}
				break
			}
		}
		c.state.Inventory[i.Key()] = i
		return c.save()
	}
	return fmt.Errorf("confirmation expired or ambiguous")
}
func dependencies(s plan.Step, r plan.Report) bool {
	if s.DependsOn == "" || s.Want == nil || s.IsSettlement() {
		return true
	}
	for _, d := range r.Steps {
		if d.Host == s.Host && d.Target == s.DependsOn && d.Want != nil && d.Action == "none" {
			return true
		}
	}
	return false
}

func executable(action string) bool {
	switch action {
	case "create", "update", "delete", "forget", "confirm-delete", "confirm-update":
		return true
	default:
		return false
	}
}

// Recalculate before each mutation. Releasing the lock between steps lets new
// policy and snapshot decisions invalidate queued work.
func (c *Engine) Run(ctx context.Context, confirmation string) (plan.Report, error) {
	return c.run(ctx, confirmation, nil)
}
func (c *Engine) run(ctx context.Context, confirmation string, wake <-chan struct{}) (plan.Report, error) {
	ctx = newRound(ctx)
	attempted := map[string]bool{}
	if confirmation == "" {
		ctx.Value(roundKey{}).(*round).automatic = true
		if err := c.independent(ctx, attempted, wake); err != nil {
			return plan.Report{}, err
		}
	}
	if wake != nil {
		ctx.Value(roundKey{}).(*round).local = true
	}
	return c.steps(ctx, confirmation, attempted)
}
func (c *Engine) steps(ctx context.Context, confirmation string, attempted map[string]bool) (plan.Report, error) {
	cache := ctx.Value(roundKey{}).(*round)

	for {
		if e := ctx.Err(); e != nil {
			return plan.Report{}, e
		}

		c.mu.Lock()
		if c.storageErr != nil {
			e := c.storageErr
			c.mu.Unlock()
			return plan.Report{}, e
		}
		r := c.calculate(ctx)
		if ctx.Err() != nil {
			c.mu.Unlock()
			return r, ctx.Err()
		}
		if !c.allowed(ctx) {
			c.mu.Unlock()
			return r, errRevoked
		}
		if err := c.settle(r); err != nil {
			c.mu.Unlock()
			return r, err
		}
		progress := false
		for _, s := range r.Steps {
			if cache.local {
				break
			}
			if cache.only != "" && s.Target != cache.only || c.busy[c.state.Scopes[s.Target]] {
				continue
			}
			k := s.Key()
			// A previously persisted transfer can predate atomic reference
			// replacement. Keep recovered cleanup authority even in manual mode.
			if previous := c.state.Inventory[k]; s.Want == nil && !slices.Equal(previous.Refs, s.Refs) {
				previous.Refs = s.Refs
				c.state.Inventory[k] = previous
				if e := c.save(); e != nil {
					c.mu.Unlock()
					return r, e
				}
			}
			if !dependencies(s, r) {
				continue
			}
			if s.Action == "none" {
				c.outcome(s, pub.Result{Status: pub.Verified})
				i := s.Item
				i.RemoteID = s.MemberID
				i.Confirmed = i.Want
				i.Last = pub.Result{Status: pub.Verified, ID: s.MemberID}
				i.Action = ""
				i.Observed = s.Seen
				if !reflect.DeepEqual(c.state.Inventory[k], i) {
					i.ObservedAt = time.Now().UTC()
					c.state.Inventory[k] = i
					if e := c.save(); e != nil {
						c.mu.Unlock()
						return r, e
					}
				}
				continue
			}
			attemptKey := k
			if s.RRset != "" {
				attemptKey = s.RRset
			} else if s.Scope != "" && s.Action == "update" && s.Confirmed != nil && s.Confirmed.Data == s.Want.Data {
				attemptKey += "/ttl"
			}
			if attempted[attemptKey] && s.Action != "forget" {
				continue
			}
			if !executable(s.Action) || s.IsSettlement() && confirmation == "" {
				continue
			}
			// Retire verified inventory as part of the previously authorized
			// deletion, including after restart. This makes no target write.
			prior := c.state.Inventory[k]
			finishDelete := s.Action == "forget" && prior.Want == nil && (prior.Action == "delete" || prior.Action == "verify")
			if confirmation != "" {
				if Confirmation(s) != confirmation && !finishDelete {
					continue
				}
			} else if (s.Mode != "auto" || c.paused(s)) && !finishDelete {
				continue
			}
			attempted[attemptKey] = true
			progress = true
			result, err := func() (pub.Result, error) {
				defer func() {
					if v := recover(); v != nil {
						c.mu.Unlock()
						panic(v)
					}
				}()
				return c.execute(ctx, s, r)
			}()
			invalidate(ctx, s.Target, s.Host)
			cache.epochs[s.Target] = c.epoch[s.Target]
			if err != nil {
				c.mu.Unlock()
				return r, err
			}

			if confirmation != "" && Confirmation(s) == confirmation {
				updated := c.calculate(ctx)
				updated.Receipt = receipt(s, result)
				if ctx.Err() == nil {
					c.remember(updated)
				}
				c.mu.Unlock()
				if result.Status != pub.Verified {
					return updated, executionError{updated.Receipt}
				}
				return updated, nil
			}

			break
		}
		if !progress && cache.only == "" {
			if confirmation == "" {
				c.remember(r)
			}
			for name := range c.state.Migrations {
				complete := true
				for _, s := range r.Steps {
					if plan.Group(s.Target, s.Host) == name && s.Action != "none" {
						complete = false
						break
					}
				}
				if complete {
					delete(c.state.Migrations, name)
					if e := c.save(); e != nil {
						c.mu.Unlock()
						return r, e
					}
				}
			}
		}
		c.mu.Unlock()
		if !progress {
			if confirmation != "" {
				return r, fmt.Errorf("confirmation expired or blocked")
			}
			return r, nil
		}
	}
}

// ResolveUnowned acknowledges a terminal first attempt. It never adopts,
// changes or deletes the observed object.
func (c *Engine) ResolveUnowned(ctx context.Context, token string) error {
	return c.resolveUnowned(ctx, token, new(plan.Receipt))
}
func (c *Engine) resolveUnowned(ctx context.Context, token string, selected *plan.Receipt) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	digest := sha256.Sum256([]byte(token))
	for key, hint := range c.resolutionHints {
		if i := c.state.Inventory[key]; hint == digest && i.UnprovenCreate() {
			ctx = context.WithValue(ctx, resolveKey{}, i.Target)
			break
		}
	}
	r := c.calculate(newRound(ctx))
	if !c.allowed(ctx) {
		return errRevoked
	}
	for _, s := range r.Steps {
		if s.Action != "resolve-unowned" || s.Scope == "" || Confirmation(s) != token {
			continue
		}
		item := c.state.Inventory[s.Key()]
		if !item.UnprovenCreate() || item.Confirmed != nil || item.Attempt != s.Attempt {
			break
		}
		next := c.state
		next.Inventory = maps.Clone(next.Inventory)
		delete(next.Inventory, s.Key())
		next.Owners = maps.Clone(next.Owners)
		next.Provisional = maps.Clone(next.Provisional)
		next.Resolutions = maps.Clone(next.Resolutions)
		next.Resolutions[item.Attempt] = s.Key()
		*selected = *receipt(s, pub.Result{Status: pub.Verified})
		next.reconcileOwners()
		if err := c.commit(next, c.platform); err != nil {
			return err
		}
		c.outcome(s, pub.Result{Status: pub.Verified})
		delete(c.problems, s.Key())
		delete(c.resolutionHints, s.Key())
		delete(c.awaiting, s.Key())
		c.summary.AwaitingConfirmation = len(c.awaiting)
		return nil
	}
	return fmt.Errorf("unowned confirmation expired or blocked")
}
