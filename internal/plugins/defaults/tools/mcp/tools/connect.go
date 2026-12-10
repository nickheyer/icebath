package tools

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Target state values for a connection operation.
const (
	TargetPending      = "pending"
	TargetInitiated    = "initiated"
	TargetConnected    = "connected"
	TargetSkipped      = "skipped"
	TargetFailed       = "failed"
	TargetNotConnected = "not_connected"
)

// Reasons a connection operation finished.
const (
	SettleAllResolved = "all_resolved"
	SettleContinue    = "continue"
	SettleDeadline    = "deadline"
	SettleInterrupt   = "interrupt"
)

// manage_connections actions
var actions = []string{"install", "enable", "authorize"}

const (
	// Maximum operation lifetime and polling interval when idle.
	operationDeadline = 600 * time.Second
	operationTick     = 5 * time.Second
	// Maximum wait for initial authorize sign-in links.
	prepareWait = 30 * time.Second
)

const cardNote = "Completed once. Do not re-ask automatically for any target the user skipped or that timed out, though a later user request for " +
	"the same app should be run. Connected target tools are callable now under the names in tools_listing. A target with " +
	"discovery_error is authorized, but its tools are unavailable. Retry discovery with manage_connections using authorize or install " +
	"without asking for consent again."

const noCardNote = "No connection card is shown for this turn. Share any connect_url with the user to open in a browser, and ask them to confirm when " +
	"finished. Connected target tools are callable now under the names in tools_listing. A target with discovery_error is authorized, but its " +
	"tools are unavailable. Retry discovery with manage_connections using authorize or install without asking for consent again. Do " +
	"not re-ask automatically for skipped or timed-out targets, though a later user request for the same app should be run."

// Target represents one server handled by a connection operation.
type Target struct {
	Name         string
	Action       string
	State        string
	Detail       string
	Instructions string
	// OAuth sign-in URL for the user, if required, and the corresponding sign-in ID.
	ConnectURL string
	Signin     string
	// Missing environment variables required from the user before installation.
	Required []mcp.EnvSpec
	// Tool names exposed after connection, and any discovery error after sign-in.
	Tools          []string
	DiscoveryError string
}

// Operation tracks a manage_connections invocation and its UI card state.
type Operation struct {
	ID       string
	Session  string
	Profile  string
	ToolCall string
	Action   string
	Deadline time.Time
	Targets  []*Target
	// Completion reason, empty while still active.
	Settled string
	Seq     int

	ops      *operations
	cfg      *config.Config
	env      *tools.Env
	detached bool
	wake     chan struct{}
	mu       sync.Mutex
	// Active sign-ins and installs keyed by target name.
	work     map[string]*work
	approved map[string]map[string]string
}

type work struct {
	signin *Signin
	done   chan struct{}
	err    error
}

// operations tracks open connection operations per session and their UI watchers.
type operations struct {
	m        *Manager
	mu       sync.Mutex
	open     map[string]*Operation
	watchers map[chan *Operation]watching
}

// watching filters operations to a profile and optional session ID.
type watching struct {
	profile, session string
}

func (w watching) sees(profile, session string) bool {
	return w.profile == profile && (w.session == "" || w.session == session)
}

func newOperations(m *Manager) *operations {
	return &operations{m: m, open: map[string]*Operation{}, watchers: map[chan *Operation]watching{}}
}

// Watch streams snapshots of matching operations for a profile (and optional session) until ctx ends.
func (o *operations) Watch(ctx context.Context, profile, session string) <-chan *Operation {
	w := watching{profile: profile, session: session}
	o.mu.Lock()
	var current []*Operation
	for _, op := range o.open {
		if w.sees(op.Profile, op.Session) {
			current = append(current, op)
		}
	}
	// Buffer all active operations plus upcoming updates before registering the watcher so initial sends never block.
	ch := make(chan *Operation, len(current)+16)
	for _, op := range current {
		ch <- op.Snapshot()
	}
	o.watchers[ch] = w
	o.mu.Unlock()
	go func() {
		<-ctx.Done()
		o.mu.Lock()
		delete(o.watchers, ch)
		o.mu.Unlock()
		close(ch)
	}()
	return ch
}

// watched reports whether an active UI watcher is listening for the profile and session.
func (o *operations) watched(profile, session string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, w := range o.watchers {
		if w.sees(profile, session) {
			return true
		}
	}
	return false
}

func (o *operations) publish(op *Operation) {
	if op.detached {
		return
	}
	snapshot := op.Snapshot()
	o.mu.Lock()
	defer o.mu.Unlock()
	for ch, w := range o.watchers {
		if w.sees(op.Profile, op.Session) {
			select {
			case ch <- snapshot:
			default:
			}
		}
	}
}

// get returns an active operation by ID if it belongs to the given profile.
func (o *operations) get(profile, id string) (*Operation, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, op := range o.open {
		if op.ID == id && op.Profile == profile {
			return op, true
		}
	}
	return nil, false
}

// Snapshot returns a deep copy of the operation's current state.
func (op *Operation) Snapshot() *Operation {
	op.mu.Lock()
	defer op.mu.Unlock()
	out := &Operation{ID: op.ID, Session: op.Session, Profile: op.Profile, ToolCall: op.ToolCall, Action: op.Action, Deadline: op.Deadline, Settled: op.Settled,
		Seq: op.Seq}
	for _, t := range op.Targets {
		c := *t
		c.Required, c.Tools = slices.Clone(t.Required), slices.Clone(t.Tools)
		out.Targets = append(out.Targets, &c)
	}
	return out
}

func (op *Operation) target(name string) *Target {
	for _, t := range op.Targets {
		if t.Name == name {
			return t
		}
	}
	return nil
}

func resolved(state string) bool { return state == TargetConnected || state == TargetSkipped }

// move transitions a target to a new state if allowed by the state machine and the operation is still open.
func (op *Operation) move(name, to string, update func(t *Target)) bool {
	op.mu.Lock()
	t := op.target(name)
	if t == nil || op.Settled != "" {
		op.mu.Unlock()
		return false
	}
	allowed := map[string][]string{TargetPending: {TargetInitiated, TargetFailed, TargetSkipped}, TargetInitiated: {TargetConnected, TargetFailed, TargetSkipped},
		TargetFailed: {TargetInitiated, TargetSkipped, TargetFailed}}
	if t.State != to && !slices.Contains(allowed[t.State], to) {
		op.mu.Unlock()
		log.Debug().Str("op", op.ID).Str("target", name).Str("from", t.State).Str("to", to).Msg("connection operation refused a move")
		return false
	}
	from := t.State
	t.State = to
	if update != nil {
		update(t)
	}
	op.Seq++
	op.mu.Unlock()
	if from != to {
		log.Info().Str("op", op.ID).Str("target", name).Str("from", from).Str("to", to).Msg("connection operation target moved")
	}
	op.wakeUp()
	op.ops.publish(op)
	return true
}

// update modifies a target's fields in place without changing its state.
func (op *Operation) update(name string, update func(t *Target)) {
	op.mu.Lock()
	if t := op.target(name); t != nil && op.Settled == "" {
		update(t)
		op.Seq++
	}
	op.mu.Unlock()
	op.ops.publish(op)
}

func (op *Operation) wakeUp() {
	select {
	case op.wake <- struct{}{}:
	default:
	}
}

func (op *Operation) settled() bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	return op.Settled != ""
}

func (op *Operation) allResolved() bool {
	op.mu.Lock()
	defer op.mu.Unlock()
	for _, t := range op.Targets {
		if !resolved(t.State) {
			return false
		}
	}
	return len(op.Targets) > 0
}

// settle marks the operation complete once and stamps unresolved targets as not connected.
func (op *Operation) settle(by string) bool {
	op.mu.Lock()
	if op.Settled != "" {
		op.mu.Unlock()
		return false
	}
	op.Settled = by
	var outcomes []string
	for _, t := range op.Targets {
		if !resolved(t.State) {
			t.State = TargetNotConnected
		}
		outcomes = append(outcomes, t.Name+"="+t.State)
	}
	op.Seq++
	op.mu.Unlock()
	log.Info().Str("op", op.ID).Str("by", by).Str("targets", strings.Join(outcomes, ", ")).Msg("connection operation completed")
	op.wakeUp()
	op.ops.publish(op)
	return true
}

// connectionError formats a JSON error response for manage_connections.
func connectionError(message string) string {
	return tools.JSON(map[string]any{"error": message})
}

// targetNames parses and deduplicates server names from the connectors argument.
func targetNames(raw any) ([]string, string) {
	var items []any
	switch v := raw.(type) {
	case nil:
		return nil, ""
	case string, map[string]any:
		items = []any{v}
	case []any:
		items = v
	default:
		return nil, "'connectors' must be a list of MCP server names or {name} objects."
	}
	names := []string{}
	for _, item := range items {
		var name string
		if obj, ok := item.(map[string]any); ok {
			var unknown []string
			for k := range obj {
				if k != "name" {
					unknown = append(unknown, k)
				}
			}
			if len(unknown) > 0 {
				slices.Sort(unknown)
				noun := "field"
				if len(unknown) > 1 {
					noun = strs.Plural(noun)
				}
				return nil, fmt.Sprintf("unknown target %s %s: a target is a server name or {\"name\": \"<server>\"}. Transport, URLs and credentials "+
					"come from the catalog manifest, never from the call.", noun, strings.Join(unknown, ", "))
			}
			name = fmt.Sprint(orNil(obj["name"]))
		} else {
			name = fmt.Sprint(orNil(item))
		}
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			return nil, "every target needs a non-empty 'name'."
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names, ""
}

// validNames checks that target names match catalog entries (for install) or configured servers (for enable/authorize).
func (m *Manager) validNames(cfg *config.Config, action string, names []string) string {
	var catalog []string
	for _, e := range m.catalog.Installable(m.config.In(cfg.Profile())) {
		catalog = append(catalog, e.Name)
	}
	configured := slices.Sorted(maps.Keys(m.pool(cfg).specs()))
	for _, name := range m.StoredNames(cfg) {
		if !slices.Contains(configured, name) {
			configured = append(configured, name)
		}
	}
	slices.Sort(configured)
	allowed := configured
	if action == "install" {
		allowed = catalog
	}
	var unknown []string
	for _, n := range names {
		if !slices.Contains(allowed, n) {
			unknown = append(unknown, n)
		}
	}
	if len(unknown) == 0 {
		return ""
	}
	servers := "MCP server"
	if len(unknown) > 1 {
		servers = strs.Plural(servers)
	}
	if action == "install" {
		out := fmt.Sprintf("unknown %s for install: %s. Install works for catalog entries only: %s.", servers, strings.Join(unknown, ", "),
			cmp.Or(strings.Join(catalog, ", "), "(empty catalog)"))
		if len(configured) > 0 {
			out += fmt.Sprintf(" Already configured (use enable/authorize): %s.", strings.Join(configured, ", "))
		}
		return out
	}
	out := fmt.Sprintf("unknown %s for %s: %s. %s works for servers already in %s: %s.", servers, action, strings.Join(unknown, ", "), action,
		"the profile's MCP servers", cmp.Or(strings.Join(configured, ", "), "(none configured)"))
	if len(catalog) > 0 {
		out += fmt.Sprintf(" Catalog entries you can install: %s.", strings.Join(catalog, ", "))
	}
	return out
}

// manage handles a manage_connections tool call, driving an interactive card when watched or running headless otherwise.
func (m *Manager) manage(ctx context.Context, call *tools.Call) string {
	action := strings.ToLower(strings.TrimSpace(fmt.Sprint(orNil(call.Args["action"]))))
	names, problem := targetNames(call.Args["connectors"])
	if problem != "" {
		return connectionError(problem)
	}
	if !slices.Contains(actions, action) {
		return connectionError(fmt.Sprintf("action must be one of %s.", strings.Join(actions, ", ")))
	}
	if len(names) == 0 {
		return connectionError(fmt.Sprintf("'%s' requires 'connectors': the MCP server names, e.g. [\"linear\"].", action))
	}
	cfg := call.Env.Config
	if problem := m.validNames(cfg, action, names); problem != "" {
		return connectionError(problem)
	}
	op := &Operation{ID: strs.Random(6), Session: call.SessionID, Profile: cfg.Profile(), ToolCall: call.ToolCallID, Action: action,
		Deadline: time.Now().Add(operationDeadline), ops: m.ops, cfg: cfg, env: call.Env, wake: make(chan struct{}, 1), work: map[string]*work{},
		approved: map[string]map[string]string{}}
	for _, name := range names {
		op.Targets = append(op.Targets, &Target{Name: name, Action: action, State: TargetPending})
	}
	if !m.ops.watched(op.Profile, call.SessionID) {
		op.detached = true
		return m.detached(ctx, op)
	}
	m.ops.mu.Lock()
	if existing := m.ops.open[call.SessionID]; existing != nil && !existing.settled() {
		m.ops.mu.Unlock()
		return connectionError(fmt.Sprintf("a connection operation is already open in this session (%s). It finishes when the user completes the card, clicks "+
			"Continue, or at its deadline. Do not start another.", existing.ID))
	}
	m.ops.open[call.SessionID] = op
	m.ops.mu.Unlock()
	defer func() {
		m.ops.mu.Lock()
		if m.ops.open[call.SessionID] == op {
			delete(m.ops.open, call.SessionID)
		}
		m.ops.mu.Unlock()
		m.close(op)
	}()
	m.prepare(ctx, op)
	if op.allResolved() {
		op.settle(SettleAllResolved)
	}
	m.ops.publish(op)
	m.drive(ctx, op)
	return m.result(op, false, cardNote, "settled")
}

// drive polls and waits on wakeups until the operation completes, times out, or is interrupted.
func (m *Manager) drive(ctx context.Context, op *Operation) {
	for !op.settled() {
		if ctx.Err() != nil {
			op.settle(SettleInterrupt)
			return
		}
		if !time.Now().Before(op.Deadline) {
			op.settle(SettleDeadline)
			return
		}
		m.observe(ctx, op)
		if op.allResolved() {
			op.settle(SettleAllResolved)
			return
		}
		t := time.NewTimer(min(operationTick, time.Until(op.Deadline)))
		select {
		case <-op.wake:
		case <-t.C:
		case <-ctx.Done():
		}
		t.Stop()
	}
}

// close cancels pending sign-ins if the operation was interrupted.
func (m *Manager) close(op *Operation) {
	op.mu.Lock()
	works := maps.Clone(op.work)
	settled := op.Settled
	op.mu.Unlock()
	for _, w := range works {
		if w.signin != nil && settled == SettleInterrupt {
			w.signin.Login.Fail(errors.New("The sign-in was canceled."))
		}
	}
}

// prepare initializes targets concurrently, starting OAuth flows or populating required install variables.
func (m *Manager) prepare(ctx context.Context, op *Operation) {
	var wg sync.WaitGroup
	for _, t := range op.Snapshot().Targets {
		switch op.Action {
		case "authorize":
			wg.Add(1)
			go func() {
				defer wg.Done()
				m.startSignin(ctx, op, t.Name, nil)
			}()
		case "install":
			entry, ok := m.Entry(op.cfg, t.Name)
			if !ok {
				m.fail(op, t.Name, fmt.Sprintf("“%s” is not in the catalog.", t.Name))
				continue
			}
			op.update(t.Name, func(t *Target) { t.Instructions, t.Required = entry.PostInstall, m.Missing(op.cfg, entry) })
		}
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(prepareWait):
	case <-ctx.Done():
	}
}

// fail transitions a target to TargetFailed and clears any pending sign-in state.
func (m *Manager) fail(op *Operation, name, detail string) {
	op.move(name, TargetFailed, func(t *Target) {
		t.Detail, t.ConnectURL, t.Signin = cmp.Or(mcp.Redact(detail), "Failed without a reason."), "", ""
	})
}

// startSignin begins an OAuth sign-in flow for a target and waits briefly for its authorization URL.
func (m *Manager) startSignin(ctx context.Context, op *Operation, name string, install *installing) {
	instructions := ""
	if entry, ok := m.Entry(op.cfg, name); ok {
		instructions = entry.PostInstall
	}
	op.update(name, func(t *Target) { t.Instructions = instructions })
	var signin *Signin
	var err error
	if install != nil {
		signin, err = m.loginWith(op.cfg, name, install.settings, "browser", install.commit)
	} else {
		signin, err = m.Login(op.cfg, name, "")
	}
	if err != nil {
		m.fail(op, name, err.Error())
		return
	}
	linkCtx, cancel := context.WithTimeout(ctx, prepareWait)
	link, code, err := signin.Login.Link(linkCtx)
	cancel()
	op.mu.Lock()
	op.work[name] = &work{signin: signin}
	op.mu.Unlock()
	if err != nil {
		select {
		case <-signin.Done:
			m.finishSignin(op, name, signin)
		default:
			m.fail(op, name, fmt.Sprintf("The sign-in link did not appear within %s.", strs.Span(prepareWait)))
		}
		return
	}
	detail := ""
	if code != "" {
		detail = "Enter the code " + code + "."
	}
	op.move(name, TargetInitiated, func(t *Target) { t.ConnectURL, t.Signin, t.Detail = link, signin.ID, detail })
}

// installing stores configuration and the commit callback for an OAuth-enabled catalog install.
type installing struct {
	settings map[string]any
	commit   func() error
}

// observe checks active target sign-ins and installations for completion.
func (m *Manager) observe(ctx context.Context, op *Operation) {
	for _, t := range op.Snapshot().Targets {
		if t.State != TargetPending && t.State != TargetInitiated {
			continue
		}
		op.mu.Lock()
		w := op.work[t.Name]
		op.mu.Unlock()
		if w == nil {
			continue
		}
		if w.signin != nil {
			select {
			case <-w.signin.Done:
				m.finishSignin(op, t.Name, w.signin)
			default:
			}
			continue
		}
		select {
		case <-w.done:
			op.mu.Lock()
			delete(op.work, t.Name)
			op.mu.Unlock()
			if w.err != nil {
				m.failInstall(op, t.Name, w.err.Error())
				continue
			}
			m.connected(ctx, op, t.Name, "")
		default:
		}
	}
}

func (m *Manager) finishSignin(op *Operation, name string, signin *Signin) {
	op.mu.Lock()
	delete(op.work, name)
	op.mu.Unlock()
	if signin.Err != nil {
		if op.Action == "install" {
			m.failInstall(op, name, signin.Reason())
			return
		}
		m.fail(op, name, signin.Reason())
		return
	}
	m.connected(context.Background(), op, name, "")
}

// failInstall restores required environment prompts on install failure so the card re-renders the input form.
func (m *Manager) failInstall(op *Operation, name, detail string) {
	if entry, ok := m.Entry(op.cfg, name); ok {
		op.update(name, func(t *Target) { t.Required = entry.Auth.Env })
	}
	m.fail(op, name, detail)
}

// connected connects a newly configured server if enabled and marks its target connected with its tool list.
func (m *Manager) connected(ctx context.Context, op *Operation, name, discovery string) {
	p := m.pool(op.cfg)
	if s, ok := p.spec(name); ok && s.Enabled {
		p.mu.Lock()
		srv := p.servers[name]
		p.mu.Unlock()
		if srv == nil || !srv.available() {
			if _, err := p.connect(ctx, s); err != nil {
				discovery = describe(err)
			}
		}
	}
	names := m.ServerTools(op.cfg, name)
	op.move(name, TargetConnected, func(t *Target) {
		t.Tools, t.DiscoveryError, t.ConnectURL, t.Signin, t.Required = names, discovery, "", "", nil
	})
}

// Respond applies user decisions from a connection card to an active operation.
func (m *Manager) Respond(profile, id string, answers []Answer, settle bool) error {
	op, ok := m.ops.get(profile, id)
	if !ok {
		return errors.New("This connection card is no longer open.")
	}
	for _, a := range answers {
		t := op.Snapshot().target(strings.ToLower(strings.TrimSpace(a.Name)))
		if t == nil {
			continue
		}
		switch a.Status {
		case "skipped":
			op.mu.Lock()
			w := op.work[t.Name]
			delete(op.work, t.Name)
			op.mu.Unlock()
			if w != nil && w.signin != nil {
				w.signin.Login.Fail(ErrSkippedTarget)
			}
			op.move(t.Name, TargetSkipped, nil)
		case "approved":
			switch t.State {
			case TargetPending, TargetFailed:
				m.approve(op, t, a.Env)
			}
		}
	}
	if settle && !op.allResolved() {
		op.settle(SettleContinue)
	}
	return nil
}

// ErrSkippedTarget indicates the user skipped the server in the connection card.
var ErrSkippedTarget = errors.New("You skipped this server.")

// Answer represents a user's action and environment values for one target in a connection card.
type Answer struct {
	Name   string
	Status string
	Env    map[string]string
}

// approve starts target execution (OAuth sign-in, server enable, or catalog install) after user confirmation.
func (m *Manager) approve(op *Operation, t *Target, values map[string]string) {
	ctx := context.Background()
	switch op.Action {
	case "authorize":
		op.move(t.Name, TargetInitiated, func(t *Target) { t.Detail = "" })
		go m.startSignin(ctx, op, t.Name, nil)
	case "enable":
		if !op.move(t.Name, TargetInitiated, func(t *Target) { t.Detail = "" }) {
			return
		}
		go func() {
			if err := m.Enable(op.cfg, t.Name, true); err != nil {
				m.fail(op, t.Name, err.Error())
				return
			}
			m.connected(ctx, op, t.Name, "")
		}()
	case "install":
		entry, ok := m.Entry(op.cfg, t.Name)
		if !ok {
			m.fail(op, t.Name, fmt.Sprintf("“%s” is not in the catalog.", t.Name))
			return
		}
		op.mu.Lock()
		approved := maps.Clone(op.approved[t.Name])
		if approved == nil {
			approved = map[string]string{}
		}
		for k, v := range values {
			if v = strings.TrimSpace(v); v != "" {
				approved[k] = v
			}
		}
		op.approved[t.Name] = approved
		op.mu.Unlock()
		var missing []mcp.EnvSpec
		for _, spec := range m.Missing(op.cfg, entry) {
			if spec.Required && approved[spec.Name] == "" {
				missing = append(missing, spec)
			}
		}
		if len(missing) > 0 {
			names := make([]string, len(missing))
			for i, spec := range missing {
				names[i] = spec.Name
			}
			op.update(t.Name, func(t *Target) {
				t.Required, t.Detail = missing, "Waiting for values: "+strings.Join(names, ", ")+"."
			})
			return
		}
		if !op.move(t.Name, TargetInitiated, func(t *Target) { t.Required, t.Detail = nil, "" }) {
			return
		}
		go m.install(ctx, op, entry, approved)
	}
}

// install clones and configures a catalog entry, running OAuth sign-in or a verification probe before saving.
func (m *Manager) install(ctx context.Context, op *Operation, entry mcp.Entry, values map[string]string) {
	for k := range values {
		if !slices.ContainsFunc(entry.Auth.Env, func(spec mcp.EnvSpec) bool { return spec.Name == k }) {
			m.failInstall(op, entry.Name, fmt.Sprintf("Catalog entry %s does not accept %s, so it was not installed.", entry.Name, k))
			return
		}
	}
	var output bytes.Buffer
	dir, err := m.GitInstall(ctx, op.cfg, entry, &output)
	if err != nil {
		m.failInstall(op, entry.Name, err.Error())
		return
	}
	settings := m.InstallConfig(op.cfg, entry, dir, values)
	commit := func() error {
		if issues, err := m.Save(op.cfg, entry.Name, settings); err != nil || len(issues) > 0 {
			return cmp.Or(err, fmt.Errorf("%s was not installed because its configuration failed security validation.", entry.Name))
		}
		for _, spec := range entry.Auth.Env {
			if v := values[spec.Name]; v != "" && spec.Secret {
				if err := m.SetValue(op.cfg, spec.Name, v); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if entry.Auth.Type == "oauth" && entry.Auth.Provider == "" {
		m.startSignin(ctx, op, entry.Name, &installing{settings: settings, commit: commit})
		return
	}
	w := &work{done: make(chan struct{})}
	op.mu.Lock()
	op.work[entry.Name] = w
	op.mu.Unlock()
	go func() {
		defer func() {
			close(w.done)
			op.wakeUp()
		}()
		if _, w.err = m.Probe(ctx, op.cfg, entry.Name, settings, 0, values); w.err == nil {
			w.err = commit()
		}
	}()
}

// detached runs all targets immediately without a UI card, returning any OAuth links in the result.
func (m *Manager) detached(ctx context.Context, op *Operation) string {
	for _, t := range op.Snapshot().Targets {
		switch op.Action {
		case "authorize":
			m.startSignin(ctx, op, t.Name, nil)
		case "enable":
			op.move(t.Name, TargetInitiated, nil)
			if err := m.Enable(op.cfg, t.Name, true); err != nil {
				m.fail(op, t.Name, err.Error())
				continue
			}
			m.connected(ctx, op, t.Name, "")
		case "install":
			entry, ok := m.Entry(op.cfg, t.Name)
			if !ok {
				m.fail(op, t.Name, fmt.Sprintf("“%s” is not in the catalog.", t.Name))
				continue
			}
			var missing []string
			for _, spec := range m.Missing(op.cfg, entry) {
				if spec.Required {
					missing = append(missing, spec.Name)
				}
			}
			if len(missing) > 0 {
				m.fail(op, t.Name, fmt.Sprintf("%s is not set. Configure it under Values in /mcp, then install the server again.",
					strings.Join(missing, ", ")))
				continue
			}
			op.move(t.Name, TargetInitiated, nil)
			m.install(ctx, op, entry, map[string]string{})
			op.mu.Lock()
			w := op.work[t.Name]
			op.mu.Unlock()
			if w != nil && w.done != nil {
				select {
				case <-w.done:
				case <-ctx.Done():
				}
				m.observe(ctx, op)
			}
		}
	}
	status := "settled"
	for _, t := range op.Snapshot().Targets {
		if t.State == TargetInitiated {
			status = "initiated"
		}
	}
	return m.result(op, true, noCardNote, status)
}

// result formats the operation outcome and connected tool summaries as JSON for the model.
func (m *Manager) result(op *Operation, links bool, note, status string) string {
	snap := op.Snapshot()
	var targets []any
	for _, t := range snap.Targets {
		row := map[string]any{"name": t.Name, "kind": "mcp", "action": t.Action, "state": t.State}
		if t.Detail != "" {
			row["detail"] = t.Detail
		}
		if links && t.ConnectURL != "" {
			row["connect_url"] = t.ConnectURL
		}
		if snap.Settled == "" && t.Instructions != "" {
			row["instructions"] = t.Instructions
		}
		if len(t.Required) > 0 && snap.Settled == "" {
			var required []any
			for _, spec := range t.Required {
				required = append(required, map[string]any{"name": spec.Name, "prompt": spec.Prompt, "required": spec.Required, "secret": spec.Secret})
			}
			row["required_env"] = required
		}
		if t.State == TargetConnected {
			row["tools"] = t.Tools
			if listing := m.listing(op.cfg, t.Tools); listing != "" {
				row["tools_listing"] = listing
			}
		}
		if t.DiscoveryError != "" {
			row["discovery_error"] = t.DiscoveryError
		}
		targets = append(targets, row)
	}
	out := map[string]any{"op_id": snap.ID, "seq": snap.Seq, "deadline_at": float64(snap.Deadline.UnixNano()) / 1e9, "targets": targets, "status": status, "note": note}
	if snap.Settled != "" {
		out["settled_by"] = snap.Settled
	}
	return tools.JSON(out)
}

// listing formats tool names and first-line descriptions truncated to 1500 characters.
func (m *Manager) listing(cfg *config.Config, names []string) string {
	var b strings.Builder
	for _, def := range m.pool(cfg).definitions() {
		if !slices.Contains(names, def.Name) {
			continue
		}
		description, _ := def.Schema["description"].(string)
		description, _, _ = strings.Cut(description, "\n")
		line := def.Name
		if description != "" {
			line += ": " + description
		}
		if b.Len()+len(line)+1 > 1500 {
			b.WriteString("...")
			break
		}
		b.WriteString(line + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// Wake triggers an immediate poll on an active operation.
func (m *Manager) Wake(profile, id string) {
	if op, ok := m.ops.get(profile, id); ok {
		op.wakeUp()
	}
}

// Retry re-runs failed or pending targets on an active operation.
func (m *Manager) Retry(profile, id string, names []string) error {
	op, ok := m.ops.get(profile, id)
	if !ok {
		return errors.New("This connection card is no longer open.")
	}
	if op.settled() {
		return errors.New("This connection card is finished and can no longer change.")
	}
	for _, name := range names {
		if t := op.Snapshot().target(name); t != nil {
			op.mu.Lock()
			values := op.approved[name]
			op.mu.Unlock()
			m.approve(op, t, values)
		}
	}
	return nil
}

// WatchOperations subscribes to connection operation updates for a profile and optional session.
func (m *Manager) WatchOperations(ctx context.Context, profile, session string) <-chan *Operation {
	return m.ops.Watch(ctx, profile, session)
}
