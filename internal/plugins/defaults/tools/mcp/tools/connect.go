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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/connections"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/toolsearch"
)

// manage_connections actions. Status and display read the servers; install, enable and authorize run an operation.
var (
	actions     = []string{"status", "display", "install", "enable", "authorize"}
	workActions = []string{"install", "enable", "authorize"}
)

const (
	// One wait for every sign-in link of a call: the flows start together, so a slow provider does not delay the others.
	prepareWait = 30 * time.Second
	// How long a connected target waits for a server that is still registering its tools.
	registrationWait = 30 * time.Second
	// Token budget of the tool listing a connected target carries in the result.
	listingBudget = 1500
)

const cardNote = "Settled once. Do not re-ask on your own for any target the user skipped or that timed out, though a later request from the " +
	"USER for the same server is not a re-ask, so run it. Connected targets' tools are callable now and are named under tools_listing. A " +
	"target with discovery_error is authorized, but its tools are unavailable. Retry discovery with manage_connections using that target's " +
	"authorize, enable or install action without asking for consent again."

const unpromptedNote = "No client shows the user a connection prompt for this turn. Show any connect_url to the user so they open it in a " +
	"browser, then ask them " +
	"to say when they are done. Connected targets' tools are callable now and are named under tools_listing. A target with discovery_error " +
	"is authorized, but its tools are unavailable. Retry discovery with manage_connections using that target's authorize, enable or install " +
	"action without asking for consent again. Do not re-ask on your own for skipped or timed-out targets, though a later request from the " +
	"USER for the same server is not a re-ask, so run it."

const statusNote = "Connected servers' tools are callable now. Use install for a catalog entry, enable for a disabled server, and authorize " +
	"for a server that needs sign-in."

const unshownNote = "No client can show the user a connection prompt for this turn, so this is the status of the MCP servers instead. " +
	"Tell the user to browse the catalog with /mcp catalog and to add servers with /mcp install <entry> or /mcp add."

const sideRefusal = "manage_connections needs the user to answer a connection prompt, which a background fork or side question cannot " +
	"show. Continue without the server, or ask for it in the main chat."

// keptNote is the detail of a target skipped after its authorization had already committed.
const keptNote = "The authorization had already completed when this was canceled, so it was kept. Run the same action again to list the tools."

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
					"come from the catalog manifest or the server's settings, never from the call.", noun, strings.Join(unknown, ", "))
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
func (m *Servers) validNames(cfg *config.Config, action string, names []string) string {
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

// surface decides how this turn can reach the user: a side agent cannot run connections, a watched session gets a connection prompt,
// and every other turn gets links in the result.
func (m *Servers) surface(ctx context.Context, profile, session string) connections.Surface {
	switch {
	case hooks.TurnOf(ctx).Fork != "":
		return connections.Side
	case m.ops.Watched(profile, session):
		return connections.Prompt
	}
	return connections.Link
}

// manage handles a manage_connections tool call, holding a connection prompt open when the session is watched or running at once
// otherwise.
func (m *Servers) manage(ctx context.Context, call *tools.Call) string {
	action := cmp.Or(strings.ToLower(strings.TrimSpace(fmt.Sprint(orNil(call.Args["action"])))), "status")
	names, problem := targetNames(call.Args["connectors"])
	if problem != "" {
		return connectionError(problem)
	}
	if !slices.Contains(actions, action) {
		return connectionError(fmt.Sprintf("action must be one of %s. install takes catalog entry names, enable and authorize take configured "+
			"server names, and status and display take optional names.", strings.Join(actions, ", ")))
	}
	cfg := call.Env.Config
	surface := m.surface(ctx, cfg.Profile(), call.SessionID)
	if surface == connections.Side {
		return connectionError(sideRefusal)
	}
	switch action {
	case "status":
		return tools.JSON(m.status(cfg, names, statusNote))
	case "display":
		if surface != connections.Prompt {
			return tools.JSON(m.status(cfg, nil, unshownNote))
		}
		return m.display(ctx, call, names)
	}
	if len(names) == 0 {
		return connectionError(fmt.Sprintf("'%s' requires 'connectors': the MCP server names, e.g. [\"linear\"].", action))
	}
	if problem := m.validNames(cfg, action, names); problem != "" {
		return connectionError(problem)
	}
	targets := make([]*connections.Target, 0, len(names))
	for _, name := range names {
		targets = append(targets, &connections.Target{Name: name, Kind: connections.MCP, Action: action, State: connections.Pending,
			Launch: m.launchFor(cfg, action, name)})
	}
	op := connections.New(call.SessionID, cfg.Profile(), call.ToolCallID, action, targets)
	r := &serverRunner{m: m, action: action, cfg: cfg, env: call.Env, work: map[string]*work{}, approved: map[string]map[string]string{}}
	if surface != connections.Prompt {
		return m.detached(ctx, r, op)
	}
	if err := m.ops.Run(ctx, op, r); err != nil {
		return connectionError(err.Error())
	}
	return m.result(call.Env, op, false, cardNote, "settled")
}

// launchFor describes what an MCP row will run or contact: the catalog manifest's transport for install, the saved settings otherwise.
func (m *Servers) launchFor(cfg *config.Config, action, name string) *connections.Launch {
	if action == "install" {
		if entry, ok := m.Entry(cfg, name); ok {
			return launchTarget(entryConfig(entry, installDirRef))
		}
		return nil
	}
	if s, ok := m.pool(cfg).spec(name); ok {
		return launchTarget(s.Raw)
	}
	if raw := m.Stored(cfg, name); raw != nil {
		return launchTarget(raw)
	}
	return nil
}

// available reports whether a server state means its tools are callable.
func available(state string) bool {
	return state == "connected" || state == "lazy" || state == "recycled"
}

// status lists the profile's MCP servers, or the named ones, with whether each is connected, and the catalog entries not yet installed.
func (m *Servers) status(cfg *config.Config, names []string, note string) map[string]any {
	servers := []map[string]any{}
	installed := map[string]bool{}
	for _, s := range m.Status(cfg) {
		installed[s.Name] = true
		if len(names) > 0 && !slices.Contains(names, s.Name) {
			continue
		}
		row := map[string]any{"name": s.Name, "state": s.State, "shown": s.Words(), "connected": available(s.State), "enabled": s.Enabled,
			"transport": s.Transport, "tools": s.Tools}
		if s.OAuth {
			row["signed_in"] = s.SignedIn
		}
		if len(s.Missing) > 0 {
			row["missing"] = s.Missing
		}
		if s.Error != "" {
			row["error"] = s.Error
		}
		servers = append(servers, row)
	}
	catalog := []string{}
	for _, e := range m.catalog.Installable(m.config.In(cfg.Profile())) {
		if !installed[e.Name] && (len(names) == 0 || slices.Contains(names, e.Name)) {
			catalog = append(catalog, e.Name)
		}
	}
	return map[string]any{"status": "ok", "servers": servers, "catalog": catalog, "note": note}
}

// connectedNames returns the servers whose tools are callable now.
func (m *Servers) connectedNames(cfg *config.Config) []string {
	var out []string
	for _, s := range m.Status(cfg) {
		if available(s.State) {
			out = append(out, s.Name)
		}
	}
	return out
}

// display offers the user the servers to browse, with names suggested first, and holds the call until the user continues, types an
// answer, the deadline passes or the turn ends. Connecting happens through the user's own /mcp commands and McpService calls, never
// through this operation.
func (m *Servers) display(ctx context.Context, call *tools.Call, suggested []string) string {
	cfg := call.Env.Config
	before := m.connectedNames(cfg)
	op := connections.New(call.SessionID, cfg.Profile(), call.ToolCallID, "display", nil)
	op.Display = &connections.Display{Suggested: suggested}
	if err := m.ops.Run(ctx, op, displayRunner{}); err != nil {
		return connectionError(err.Error())
	}
	snap := op.Snapshot()
	after := m.connectedNames(cfg)
	out := map[string]any{"connected": after, "newly_connected": slices.DeleteFunc(slices.Clone(after), func(name string) bool {
		return slices.Contains(before, name)
	}), "suggested": suggested}
	if snap.Display != nil && snap.Display.Said != "" {
		out["said"] = snap.Display.Said
	}
	// A user who connected a server and walked away still gets it reported.
	if snap.Settled == connections.Deadline {
		out["timed_out"] = true
	}
	return tools.JSON(out)
}

// displayRunner drives the prompt that offers servers, which has no targets: only Continue, the user's typed words, the deadline or the turn's end
// settle it.
type displayRunner struct{}

func (displayRunner) Prepare(context.Context, *connections.Operation) {}

func (displayRunner) Observe(context.Context, *connections.Operation) {}

func (displayRunner) Answer(op *connections.Operation, answer connections.Answer) error {
	said := strings.TrimSpace(answer.Said)
	if said != "" {
		op.Said(said)
	}
	if said != "" || answer.Continue {
		op.Settle(connections.Continue)
	}
	return nil
}

func (displayRunner) Retry(*connections.Operation, []string) error {
	return &connections.Refusal{Reason: connections.UnknownTarget, Message: "A prompt that offers servers has no targets to run again."}
}

func (displayRunner) Close(*connections.Operation) {}

// serverRunner is the MCP work behind one operation: sign-ins, enables and catalog installs in flight, and the values the user approved.
type serverRunner struct {
	m      *Servers
	action string
	cfg    *config.Config
	env    *tools.Env
	mu     sync.Mutex
	// Sign-ins and installs in flight, by target name.
	work map[string]*work
	// Credential values the user approved per target, kept for a Try again.
	approved map[string]map[string]string
}

// work is one target's sign-in or install in flight, which the watcher reads.
type work struct {
	signin *Signin
	done   chan struct{}
	err    error
}

// installing stores configuration and the commit callback for an OAuth-enabled catalog install.
type installing struct {
	settings map[string]any
	commit   func() error
	// Setup values the user approved, which the sign-in probe reads before anything is saved.
	values map[string]string
}

func (r *serverRunner) workOf(name string) *work {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.work[name]
}

func (r *serverRunner) setWork(name string, w *work) {
	r.mu.Lock()
	if w == nil {
		delete(r.work, name)
	} else {
		r.work[name] = w
	}
	r.mu.Unlock()
}

// Prepare starts every sign-in at once and waits for their links once, or fills each install row with its setup notes and the values
// it still needs. Enable needs nothing before approval.
func (r *serverRunner) Prepare(ctx context.Context, op *connections.Operation) {
	targets := op.Snapshot().Targets
	switch r.action {
	case "authorize":
		var wg sync.WaitGroup
		for _, t := range targets {
			wg.Go(func() { r.startSignin(ctx, op, t.Name, nil) })
		}
		wg.Wait()
	case "install":
		for _, t := range targets {
			entry, ok := r.m.Entry(r.cfg, t.Name)
			if !ok {
				r.fail(op, t.Name, fmt.Sprintf("“%s” is not in the catalog.", t.Name))
				continue
			}
			missing := r.m.Missing(r.cfg, entry)
			r.refresh(op, t.Name, func(t *connections.Target) { t.Instructions, t.Required = entry.PostInstall, missing })
		}
	}
}

// Observe reads every live target's work: a finished sign-in or install moves its row.
func (r *serverRunner) Observe(ctx context.Context, op *connections.Operation) {
	for _, t := range op.Snapshot().Targets {
		if op.Done() {
			return
		}
		if t.State != connections.Pending && t.State != connections.Initiated {
			continue
		}
		w := r.workOf(t.Name)
		if w == nil {
			continue
		}
		if w.signin != nil {
			select {
			case <-w.signin.Done:
				r.finishSignin(ctx, op, t.Name, w.signin)
			default:
			}
			continue
		}
		select {
		case <-w.done:
			r.setWork(t.Name, nil)
			if w.err != nil {
				r.failInstall(op, t.Name, detailOf(w.err))
				continue
			}
			r.connected(ctx, op, t.Name, "")
		default:
		}
	}
}

// Answer folds the user's reply in: a skip, an approval that starts the backend's work, and Continue. A client never reports an
// outcome, so any other claim moves nothing.
func (r *serverRunner) Answer(op *connections.Operation, answer connections.Answer) error {
	for _, a := range answer.Targets {
		name := strings.ToLower(strings.TrimSpace(a.Name))
		t := op.Snapshot().Target(name)
		if t == nil {
			continue
		}
		switch a.Status {
		case connections.Skip:
			kept := r.cancel(name)
			_, err := op.Transition(name, connections.Skipped, connections.User, func(t *connections.Target) {
				if kept {
					t.Detail = keptNote
				}
			})
			// A row the backend resolved before this move landed has nothing to move; a settled operation is frozen.
			if illegal, ok := errors.AsType[*connections.IllegalTransition](err); ok {
				if now := op.Snapshot().Target(name); now != nil && !now.Resolved() && !op.Done() {
					return illegal
				}
			}
		case connections.Approved:
			if t.State == connections.Pending || t.State == connections.Failed {
				r.approve(op, t.Name, t.State, a.Env)
			}
		}
	}
	if answer.Continue && !op.AllResolved() {
		op.Settle(connections.Continue)
	}
	return nil
}

// Retry runs the named failed targets again with the values the user approved before.
func (r *serverRunner) Retry(op *connections.Operation, names []string) error {
	if op.Done() {
		return &connections.Refusal{Reason: connections.ReissueRefused, Message: "The operation has settled."}
	}
	for _, name := range names {
		if t := op.Snapshot().Target(name); t != nil {
			r.mu.Lock()
			values := maps.Clone(r.approved[name])
			r.mu.Unlock()
			r.approve(op, name, t.State, values)
		}
	}
	return nil
}

// Close stops sign-ins still waiting on the browser when the user ended the turn. Otherwise they are left to finish: the prompt ended,
// not the authorization, and a sign-in that commits later reconnects its server so the tools are there on the next turn.
func (r *serverRunner) Close(op *connections.Operation) {
	r.mu.Lock()
	works := maps.Clone(r.work)
	clear(r.work)
	r.mu.Unlock()
	if op.Snapshot().Settled != connections.Interrupt {
		return
	}
	for _, w := range works {
		if w.signin != nil {
			w.signin.Cancel(errors.New("The sign-in was canceled because the turn ended."))
		}
	}
}

// cancel stops a target's sign-in so a late reply cannot be adopted, reporting whether it had already committed.
func (r *serverRunner) cancel(name string) bool {
	w := r.workOf(name)
	r.setWork(name, nil)
	return w != nil && w.signin != nil && w.signin.Cancel(ErrSkippedTarget)
}

// ErrSkippedTarget indicates the user skipped the server in the connection prompt.
var ErrSkippedTarget = errors.New("You skipped this server.")

// actorFor returns who causes a move out of state: running a failed row again is the user's move, a first attempt the backend's.
func actorFor(state connections.State) connections.Actor {
	if state == connections.Failed {
		return connections.User
	}
	return connections.Watcher
}

// move transitions a target, dropping the move when the operation settled first; any other refusal is logged and dropped too.
func (r *serverRunner) move(op *connections.Operation, name string, to connections.State, actor connections.Actor, set func(t *connections.Target)) bool {
	change, err := op.Transition(name, to, actor, set)
	switch {
	case err == nil:
		return change != nil
	case errors.Is(err, connections.ErrSettled):
		log.Debug().Str("op", op.ID).Str("target", name).Str("to", string(to)).Msg("connection move dropped because the operation settled first")
	default:
		log.Debug().Str("op", op.ID).Str("target", name).Err(err).Msg("connection move refused")
	}
	return false
}

// refresh changes a target's fields without a state change, dropping the write once the operation settled.
func (r *serverRunner) refresh(op *connections.Operation, name string, set func(t *connections.Target)) {
	if err := op.Refresh(name, connections.Watcher, set); err != nil && !errors.Is(err, connections.ErrSettled) {
		log.Debug().Str("op", op.ID).Str("target", name).Err(err).Msg("connection refresh refused")
	}
}

// fail reports a failure whatever the row was doing: a repeated failure has no state change, only newer text, and whatever link the
// row was offering is dead.
func (r *serverRunner) fail(op *connections.Operation, name, detail string) {
	detail = cmp.Or(mcp.Redact(detail), "Failed without a reason.")
	clean := func(t *connections.Target) { t.Detail, t.ConnectURL, t.Signin = detail, "", "" }
	if t := op.Snapshot().Target(name); t != nil && t.State == connections.Failed {
		r.refresh(op, name, clean)
		return
	}
	r.move(op, name, connections.Failed, connections.Watcher, clean)
}

// failInstall restores the credential prompts on an install failure so the user is asked for them again.
func (r *serverRunner) failInstall(op *connections.Operation, name, detail string) {
	if entry, ok := r.m.Entry(r.cfg, name); ok {
		r.refresh(op, name, func(t *connections.Target) { t.Required = entry.Auth.Env })
	}
	r.fail(op, name, detail)
}

// detailOf words a failure for the user, saying what happened when an error carries only its kind.
func detailOf(err error) string {
	switch err.Error() {
	case context.Canceled.Error():
		return "Tool discovery was interrupted. Run the same action again to list the tools."
	case context.DeadlineExceeded.Error():
		return "The server did not answer in time."
	}
	return err.Error()
}

// approve starts a target's work once the user approves it, or runs a failed row again: a sign-in, an enable, or a catalog install.
// Authorize needs no approval for a pending row, because its link was minted in Prepare and the user opens it.
func (r *serverRunner) approve(op *connections.Operation, name string, state connections.State, values map[string]string) {
	ctx := r.m.ctx
	actor := actorFor(state)
	switch r.action {
	case "authorize":
		if state == connections.Pending {
			return
		}
		go r.startSignin(ctx, op, name, nil)
	case "enable":
		if !r.move(op, name, connections.Initiated, actor, func(t *connections.Target) { t.Detail = "" }) {
			return
		}
		go func() {
			if err := r.m.Enable(r.cfg, name, true); err != nil {
				r.fail(op, name, detailOf(err))
				return
			}
			r.connected(ctx, op, name, "")
		}()
	case "install":
		entry, ok := r.m.Entry(r.cfg, name)
		if !ok {
			r.fail(op, name, fmt.Sprintf("“%s” is not in the catalog.", name))
			return
		}
		r.mu.Lock()
		approved := maps.Clone(r.approved[name])
		if approved == nil {
			approved = map[string]string{}
		}
		for k, v := range values {
			if v = strings.TrimSpace(v); v != "" {
				approved[k] = v
			}
		}
		r.approved[name] = approved
		r.mu.Unlock()
		var missing []mcp.EnvSpec
		for _, spec := range r.m.Missing(r.cfg, entry) {
			if spec.Required && approved[spec.Name] == "" {
				missing = append(missing, spec)
			}
		}
		if len(missing) > 0 {
			names := make([]string, len(missing))
			for i, spec := range missing {
				names[i] = spec.Name
			}
			r.refresh(op, name, func(t *connections.Target) {
				t.Required, t.Detail = missing, "Waiting for values: "+strings.Join(names, ", ")+"."
			})
			return
		}
		if !r.move(op, name, connections.Initiated, actor, func(t *connections.Target) { t.Required, t.Detail = nil, "" }) {
			return
		}
		go r.install(ctx, op, entry, approved)
	}
}

// startSignin begins a target's OAuth sign-in and waits briefly for its link. Saved tokens that still work connect with no browser step.
func (r *serverRunner) startSignin(ctx context.Context, op *connections.Operation, name string, install *installing) {
	instructions := ""
	if entry, ok := r.m.Entry(r.cfg, name); ok {
		instructions = entry.PostInstall
	}
	if instructions != "" {
		r.refresh(op, name, func(t *connections.Target) { t.Instructions = instructions })
	}
	opts := signing{flow: "browser", reuse: true}
	raw := map[string]any(nil)
	if install != nil {
		raw, opts.commit, opts.values = install.settings, install.commit, install.values
	} else {
		// A configured server signs in the way Login does: an extension's server keeps its settings in the extension, and its tokens in
		// the extension's own folder.
		if s, ok := r.m.pool(r.cfg).spec(name); ok {
			var err error
			if raw, opts.commit, err = r.m.adopted(r.cfg, s); err != nil {
				r.fail(op, name, err.Error())
				return
			}
			opts.owner = s.Extension
		} else {
			raw, opts.commit = r.oauthOn(name, r.m.Stored(r.cfg, name))
		}
		opts.flow = ""
	}
	// An install row that fails draws its credential form again.
	fail := r.fail
	if install != nil {
		fail = r.failInstall
	}
	signin, err := r.m.loginWith(r.cfg, name, raw, opts)
	if err != nil {
		fail(op, name, err.Error())
		return
	}
	r.setWork(name, &work{signin: signin})
	linkCtx, cancel := context.WithTimeout(ctx, prepareWait)
	defer cancel()
	// A sign-in that finishes with no link (saved tokens still worked, or it failed) ends the wait at once.
	go func() {
		select {
		case <-signin.Done:
			cancel()
		case <-linkCtx.Done():
		}
	}()
	link, code, err := signin.Login.Link(linkCtx)
	if err != nil {
		select {
		case <-signin.Done:
			r.finishSignin(ctx, op, name, signin)
		default:
			// A flow that never published its link is stopped, so it cannot sign in later behind a failed row.
			late := fmt.Sprintf("The sign-in link did not appear within %s.", strs.Span(prepareWait))
			r.setWork(name, nil)
			signin.Cancel(errors.New(late))
			fail(op, name, late)
		}
		return
	}
	var details []string
	if code != "" {
		details = append(details, "Enter the code "+code+".")
	}
	if note := signin.Login.Note(); note != "" {
		details = append(details, note)
	}
	from := connections.Pending
	if t := op.Snapshot().Target(name); t != nil {
		from = t.State
	}
	show := func(t *connections.Target) {
		t.ConnectURL, t.Signin, t.Detail = link, signin.ID, strings.Join(details, " ")
	}
	// An install row moved to initiated when the user approved it, so its link arrives as new text on the same state.
	if from == connections.Initiated {
		r.refresh(op, name, show)
		return
	}
	r.move(op, name, connections.Initiated, actorFor(from), show)
}

// oauthOn returns a configured server's settings with OAuth turned on, which authorize does for a remote server that has it off, and
// the commit that saves that setting once the sign-in succeeds. A server already using OAuth keeps its settings and saves nothing.
func (r *serverRunner) oauthOn(name string, raw map[string]any) (map[string]any, func() error) {
	if raw == nil || strings.EqualFold(strings.TrimSpace(fmt.Sprint(orNil(raw["auth"]))), "oauth") {
		return raw, nil
	}
	on := maps.Clone(raw)
	on["auth"] = "oauth"
	return on, func() error {
		issues, err := r.m.Save(r.cfg, name, on)
		if err != nil {
			return err
		}
		if len(issues) > 0 {
			return errors.New(strings.Join(issues, " "))
		}
		return nil
	}
}

// finishSignin moves a target once its sign-in ended: connected, with any discovery error, or failed.
func (r *serverRunner) finishSignin(ctx context.Context, op *connections.Operation, name string, signin *Signin) {
	r.setWork(name, nil)
	if signin.Err != nil {
		if r.action == "install" {
			r.failInstall(op, name, signin.Reason())
			return
		}
		r.fail(op, name, signin.Reason())
		return
	}
	r.connected(ctx, op, name, signin.Discovery)
}

// connected marks a target connected with its callable tools. A server still registering is awaited rather than restarted, and one
// parked after a failed discovery is started once. A row that never showed a link, because saved tokens still worked, passes through
// initiated first, since only an attempt in flight can connect.
func (r *serverRunner) connected(ctx context.Context, op *connections.Operation, name, discovery string) {
	p := r.m.pool(r.cfg)
	if s, ok := p.spec(name); ok && s.Enabled && discovery == "" {
		discovery = p.ready(ctx, s)
	}
	names := r.m.ServerTools(r.cfg, name)
	if t := op.Snapshot().Target(name); t != nil && (t.State == connections.Pending || t.State == connections.Failed) {
		r.move(op, name, connections.Initiated, actorFor(t.State), func(t *connections.Target) { t.Detail = "" })
	}
	r.move(op, name, connections.Connected, connections.Watcher, func(t *connections.Target) {
		t.Tools, t.DiscoveryError, t.ConnectURL, t.Signin, t.Required = names, discovery, "", "", nil
	})
}

// ready waits until a server's registration finished, returning why discovery failed or "". A server still connecting past
// registrationWait is reported with whatever it has registered so far.
func (p *pool) ready(ctx context.Context, s *spec) string {
	p.mu.Lock()
	srv, connecting := p.servers[s.Name], p.connecting[s.Name]
	p.mu.Unlock()
	switch {
	case srv != nil && srv.available():
		return ""
	case srv != nil && connecting:
		waitCtx, cancel := context.WithTimeout(ctx, registrationWait)
		defer cancel()
		err := srv.wait(waitCtx)
		if err == nil || errors.Is(err, context.DeadlineExceeded) {
			return ""
		}
		return describe(err)
	}
	if _, err := p.connect(ctx, s); err != nil {
		return describe(err)
	}
	return ""
}

// install clones and configures a catalog entry, running OAuth sign-in or a verification probe before saving.
func (r *serverRunner) install(ctx context.Context, op *connections.Operation, entry mcp.Entry, values map[string]string) {
	for k := range values {
		if !slices.ContainsFunc(entry.Auth.Env, func(spec mcp.EnvSpec) bool { return spec.Name == k }) {
			r.failInstall(op, entry.Name, fmt.Sprintf("Catalog entry %s does not accept %s, so it was not installed.", entry.Name, k))
			return
		}
	}
	var output bytes.Buffer
	dir, err := r.m.GitInstall(ctx, r.cfg, entry, &output)
	if err != nil {
		r.failInstall(op, entry.Name, err.Error())
		return
	}
	settings := r.m.InstallConfig(r.cfg, entry, dir, values)
	commit := func() error {
		if issues, err := r.m.Save(r.cfg, entry.Name, settings); err != nil || len(issues) > 0 {
			return cmp.Or(err, fmt.Errorf("%s was not installed because its configuration failed security validation.", entry.Name))
		}
		for _, spec := range entry.Auth.Env {
			if v := values[spec.Name]; v != "" && spec.Secret {
				if err := r.m.SetValue(r.cfg, spec.Name, v); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if entry.Auth.Type == "oauth" && entry.Auth.Provider == "" {
		r.startSignin(ctx, op, entry.Name, &installing{settings: settings, commit: commit, values: values})
		return
	}
	w := &work{done: make(chan struct{})}
	r.setWork(entry.Name, w)
	go func() {
		defer func() {
			close(w.done)
			op.Wake()
		}()
		if _, w.err = r.m.Probe(ctx, r.cfg, entry.Name, settings, 0, values); w.err == nil {
			w.err = commit()
		}
	}()
}

// detached runs every target at once without a prompt and returns any sign-in links in the result for the user to open.
func (m *Servers) detached(ctx context.Context, r *serverRunner, op *connections.Operation) string {
	for _, t := range op.Snapshot().Targets {
		switch r.action {
		case "authorize":
			r.startSignin(ctx, op, t.Name, nil)
			if w := r.workOf(t.Name); w != nil && w.signin != nil {
				select {
				case <-w.signin.Done:
					r.finishSignin(ctx, op, t.Name, w.signin)
				default:
				}
			}
		case "enable":
			r.move(op, t.Name, connections.Initiated, connections.Watcher, nil)
			if err := m.Enable(r.cfg, t.Name, true); err != nil {
				r.fail(op, t.Name, detailOf(err))
				continue
			}
			r.connected(ctx, op, t.Name, "")
		case "install":
			entry, ok := m.Entry(r.cfg, t.Name)
			if !ok {
				r.fail(op, t.Name, fmt.Sprintf("“%s” is not in the catalog.", t.Name))
				continue
			}
			var missing []string
			for _, spec := range m.Missing(r.cfg, entry) {
				if spec.Required {
					missing = append(missing, spec.Name)
				}
			}
			if len(missing) > 0 {
				r.fail(op, t.Name, fmt.Sprintf("%s is not set. Set it with /mcp value <NAME> <value>, then install the server again.",
					strings.Join(missing, ", ")))
				continue
			}
			r.move(op, t.Name, connections.Initiated, connections.Watcher, nil)
			r.install(ctx, op, entry, map[string]string{})
			if w := r.workOf(t.Name); w != nil && w.done != nil {
				select {
				case <-w.done:
				case <-ctx.Done():
				}
				r.Observe(ctx, op)
			}
		}
	}
	status := "settled"
	if slices.ContainsFunc(op.Snapshot().Targets, func(t *connections.Target) bool { return t.State == connections.Initiated }) {
		status = "initiated"
	}
	return m.result(r.env, op, true, unpromptedNote, status)
}

// result formats the operation outcome for the model, with each connected target's tools listed within a token budget.
func (m *Servers) result(env *tools.Env, op *connections.Operation, links bool, note, status string) string {
	out := op.Result(links, func(names []string) string { return m.listing(env, names) })
	out["status"], out["note"] = status, note
	return tools.JSON(out)
}

// listing renders the named tools grouped by server, degrading from summaries to names to counts to fit listingBudget tokens.
func (m *Servers) listing(env *tools.Env, names []string) string {
	groups := map[string]*toolsearch.Group{}
	var order []string
	for _, def := range m.pool(env.Config).definitions() {
		if !slices.Contains(names, def.Name) {
			continue
		}
		label := cmp.Or(def.MCP, strings.TrimPrefix(def.Toolset, "mcp-"))
		group := groups[label]
		if group == nil {
			group = &toolsearch.Group{Label: label}
			groups[label] = group
			order = append(order, label)
		}
		description, _ := def.Schema["description"].(string)
		group.Tools = append(group.Tools, toolsearch.Listed{Name: def.Name, Summary: toolsearch.Short(description, toolsearch.SummaryChars)})
	}
	listed := make([]toolsearch.Group, 0, len(order))
	for _, label := range order {
		listed = append(listed, *groups[label])
	}
	var count func(text string) int
	if env.Count != nil {
		count = func(text string) int { return env.Count(text, nil) }
	}
	text, _ := toolsearch.Listing(listed, nil, listingBudget, count, false)
	return text
}

// Operations returns the registry of open connection operations.
func (m *Servers) Operations() *connections.Live {
	return m.ops
}
