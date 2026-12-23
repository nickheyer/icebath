package tools

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/tools/schema"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Status describes the state of a configured MCP server.
type Status struct {
	Name      string
	Transport string
	// connected, configured, connecting, failed, lazy, disabled or recycled
	State string
	Error string
	Tools int
	// Raw stored configuration.
	Raw     map[string]any
	Enabled bool
	// Extension bundling this server, or empty if user-configured.
	Extension string
	OAuth     bool
	SignedIn  bool
	// True when the server stopped because it refused its OAuth credential, so it needs a new sign-in.
	NeedsAuth bool
	// Variable references (${NAME}) used in settings, and any unresolved variable names.
	Reads       []string
	Missing     []string
	Sampling    map[string]int
	Elicitation map[string]int
}

// LogPath returns the stderr log file path for the active profile's MCP servers.
func LogPath(cfg *config.Config) string {
	return logPath(cfg.ProfileDir(cfg.Profile()))
}

// Status returns the current status of each configured server without connecting.
func (m *Servers) Status(cfg *config.Config) []Status {
	p := m.pool(cfg)
	return p.status(keptValues(p.cfg))
}

// Listing returns the sorted variable names configured for the profile and the status of each server.
func (m *Servers) Listing(cfg *config.Config) ([]string, []Status) {
	p := m.pool(cfg)
	values := table(p.cfg.Get(mcpconfig.Values))
	return keptNames(values), p.status(func() map[string]any { return values })
}

// status builds sorted server Status entries using the provided variable values.
func (p *pool) status(values func() map[string]any) []Status {
	raw := table(p.cfg.Written(mcpconfig.Servers))
	workspace := p.workspaceDir()
	specs := map[string]*spec{}
	switch {
	case safe(p.cfg):
	case p.loan != nil:
		specs = p.lentSpecs()
	default:
		specs = p.configured(raw, values, workspace)
	}
	for name := range raw {
		if _, ok := specs[name]; !ok {
			if entry := table(raw[name]); entry != nil {
				s := parsed(renderWith(p.cfg, workspace, values(), nil), name, entry)
				s.Enabled = false
				specs[name] = s
			}
		}
	}
	var out []Status
	for _, name := range slices.Sorted(maps.Keys(specs)) {
		s := specs[name]
		status := Status{Name: name, Transport: s.transportName(), State: "configured", Raw: s.Raw, Enabled: s.Enabled, Extension: s.Extension,
			OAuth: s.Auth == "oauth", SignedIn: s.Auth == "oauth" && p.storeOf(name, s.Extension).HasTokens()}
		for path := range s.Missed {
			for _, m := range reference().FindAllStringSubmatch(fmt.Sprint(lookupPath(s.Raw, path)), -1) {
				if !slices.Contains(status.Missing, m[1]) {
					status.Missing = append(status.Missing, m[1])
				}
			}
		}
		sort.Strings(status.Missing)
		status.Reads = reads(s.Raw)
		p.mu.Lock()
		srv, connecting, failure := p.servers[name], p.connecting[name], p.failures[name]
		p.mu.Unlock()
		switch {
		case !s.Enabled:
			status.State = "disabled"
		case srv != nil:
			state, session, err := srv.snapshot()
			switch {
			case session != nil:
				status.State, status.Tools = "connected", p.toolsOf(srv)
			case state == stateLazy:
				status.State, status.Tools = "lazy", p.toolsOf(srv)
			case state == stateRecycled:
				status.State, status.Tools = "recycled", p.toolsOf(srv)
			case state == stateParked:
				status.State, status.Error = "failed", s.unrendered(describe(cmp.Or(err, errors.New(failure))))
				// A remote server set up with no sign-in that refuses anonymous calls takes an OAuth sign-in too, the way Login adopts one.
				anonymous := s.remote() && s.Auth == "" && len(table(s.Raw["headers"])) == 0
				status.NeedsAuth = (status.OAuth || anonymous) && mcp.AuthFailure(err)
			default:
				status.State = "connecting"
			}
			srv.mu.Lock()
			if srv.sampler != nil {
				status.Sampling = srv.sampler.Metrics()
			}
			if srv.elicitor != nil {
				status.Elicitation = srv.elicitor.Metrics()
			}
			srv.mu.Unlock()
		case connecting:
			status.State = "connecting"
		case failure != "":
			status.State, status.Error = "failed", failure
		}
		out = append(out, status)
	}
	return out
}

// lookupPath returns the value at a dotted path in m, or nil if missing.
func lookupPath(m map[string]any, path string) any {
	var v any = m
	for _, part := range strings.Split(strings.TrimPrefix(path, "."), ".") {
		name, at, indexed := strings.Cut(part, "[")
		next, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = next[name]
		if indexed {
			list, _ := v.([]any)
			var i int
			fmt.Sscanf(strings.TrimSuffix(at, "]"), "%d", &i)
			if i >= len(list) {
				return nil
			}
			v = list[i]
		}
	}
	return v
}

// Reload summarizes the servers and tools affected by a reload.
type Reload struct {
	Reconnected, Added, Removed, Failed []string
	// Servers connected once the reload finished, sorted.
	Live           []string
	Tools, Servers int
	// Revision of the MCP settings loaded.
	Rev string
	// True when a reload that finished while this one waited already loaded the asked revision, so nothing reconnected again.
	Coalesced bool
}

// Most reconnect passes one reload runs while the settings keep changing under it.
const reloadPasses = 3

// Revision returns a short digest of the profile's MCP settings: its servers, its ${NAME} values, the servers its extensions bring as
// their packages declare them, and the person's changes to those. It changes whenever a reload would load something different. The digest
// is keyed with a secret of this process, so a revision a client holds says nothing about the values, which hold API keys.
func (m *Servers) Revision(cfg *config.Config) string {
	p := m.pool(cfg)
	bundled := map[string]any{}
	for _, entry := range p.m.catalog.Bundled(p.cfg) {
		bundled[entry.Extension+"/"+entry.Name] = map[string]any{"config": entryConfig(entry, ""), "unavailable": entry.Unavailable}
	}
	data, _ := json.Marshal(map[string]any{"servers": p.cfg.Written(mcpconfig.Servers), "values": table(p.cfg.Get(mcpconfig.Values)),
		"bundled": bundled, "changes": table(p.cfg.Get(mcpconfig.Bundled))})
	mac := hmac.New(sha256.New, m.seal)
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil)[:8])
}

// Reload stops all servers in the profile, reconnects enabled servers, and notifies active sessions. Reloads of one profile run one at a
// time. A request that waited while another reload finished, and asks for no revision or the one that reload loaded, is answered by it
// instead of reconnecting everything again. rev is the settings revision the caller wants loaded, or empty for the current one.
func (m *Servers) Reload(ctx context.Context, cfg *config.Config, rev string) Reload {
	p := m.pool(cfg)
	if !p.reloadMu.TryLock() {
		p.mu.Lock()
		gen := p.reloadGen
		p.mu.Unlock()
		p.reloadMu.Lock()
		p.mu.Lock()
		coalesced, loaded := p.reloadGen > gen && (rev == "" || rev == p.loadedRev), p.loadedRev
		p.mu.Unlock()
		if coalesced {
			defer p.reloadMu.Unlock()
			r := m.settled(cfg, p)
			r.Rev, r.Coalesced = loaded, true
			return r
		}
	}
	defer p.reloadMu.Unlock()
	p.mu.Lock()
	before := slices.Sorted(maps.Keys(p.servers))
	p.mu.Unlock()
	p.close()
	p.mu.Lock()
	p.cooldown, p.strikes, p.failures = map[string]time.Time{}, map[string]int{}, map[string]string{}
	// Wait for any in-flight discovery pass to stop before running the fresh pass.
	var passes []*discovery
	if p.run != nil && p.run.alive() {
		passes = append(passes, p.run)
	}
	p.run = nil
	p.mu.Unlock()
	loaded := m.Revision(cfg)
	for pass := 0; pass < reloadPasses; pass++ {
		for _, run := range append(passes, p.discover("")) {
			select {
			case <-run.done:
			case <-ctx.Done():
			}
		}
		passes = nil
		// Settings written while the servers reconnected are picked up by one more pass, so the revision reported is the one running.
		now := m.Revision(cfg)
		if now == loaded || ctx.Err() != nil {
			break
		}
		loaded = now
	}
	// Advance the reload counter and force tool checks to re-evaluate on the next turn.
	m.mu.Lock()
	m.reloads[p.profile]++
	m.mu.Unlock()
	if m.tools != nil {
		m.tools.Reprobe()
	}
	r := m.settled(cfg, p)
	r.Rev = loaded
	// Both lists are sorted, so binary search suffices.
	for _, name := range r.Live {
		if _, had := slices.BinarySearch(before, name); had {
			r.Reconnected = append(r.Reconnected, name)
		} else {
			r.Added = append(r.Added, name)
		}
	}
	for _, name := range before {
		if _, has := slices.BinarySearch(r.Live, name); !has {
			r.Removed = append(r.Removed, name)
		}
	}
	// Announce reload results together with any pending changes, even if nothing changed.
	changed := map[string]string{}
	for change, names := range map[string][]string{changeAdded: r.Added, changeRestarted: r.Reconnected, changeRemoved: r.Removed} {
		for _, name := range names {
			changed[name] = change
		}
	}
	n, _ := p.keepChanges(changed)
	p.announce(n, r.Failed, true)
	p.mu.Lock()
	p.reloadGen++
	p.loadedRev = loaded
	p.mu.Unlock()
	return r
}

// settled reports the pool as it stands: the servers connected, their tools, and the enabled servers that failed or did not connect.
func (m *Servers) settled(cfg *config.Config, p *pool) Reload {
	var r Reload
	p.mu.Lock()
	for name, srv := range p.servers {
		if srv.available() {
			r.Live = append(r.Live, name)
		}
	}
	p.mu.Unlock()
	sort.Strings(r.Live)
	r.Servers = len(r.Live)
	r.Tools = len(p.definitions())
	for _, status := range m.Status(cfg) {
		if status.Enabled && (status.State == "failed" || status.State == "configured") {
			r.Failed = append(r.Failed, status.Name)
		}
	}
	return r
}

// Reloads returns the number of full reloads completed for the profile.
func (m *Servers) Reloads(profile string) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reloads[profile]
}

// Summary describes a tool discovered by a server probe.
type Summary struct {
	Name        string
	Description string
	// Behavior hints the server declares on the tool, or nil when it gives none.
	Hints *mcp.ToolAnnotations
	// Whether the server's tool filter lets the agent use the tool.
	On bool
}

// Probe contains the capabilities and tools discovered from a single server connection.
type Probe struct {
	Tools []Summary
	// Prompt and resource counts, or nil if unsupported or unavailable.
	Prompts, Resources *int
	// Character count of each tool's schema and description.
	SchemaChars map[string]int
	// True if the server completed the initialization handshake.
	Initialized bool
}

// Probe connects to a server once to inspect its tools, prompts, and resources without registering it. A server an extension brings
// probes with the sign-in kept in that extension's token folder.
func (m *Servers) Probe(ctx context.Context, cfg *config.Config, name string, raw map[string]any, connectTimeout time.Duration, values map[string]string) (Probe, error) {
	return m.probe(ctx, cfg, name, m.pool(cfg).bundler(name), raw, connectTimeout, values)
}

// probe runs Probe for the server name that extension brings, or for a server of the profile when extension is empty.
func (m *Servers) probe(ctx context.Context, cfg *config.Config, name, extension string, raw map[string]any, connectTimeout time.Duration,
	values map[string]string) (Probe, error) {
	return m.probeWith(ctx, cfg, name, extension, raw, connectTimeout, 0, values)
}

func (m *Servers) probeWith(ctx context.Context, cfg *config.Config, name, extension string, raw map[string]any,
	connectTimeout, loginTimeout time.Duration, values map[string]string) (Probe, error) {
	// A profile marked as running elsewhere opens no connection and starts no command.
	if refused := profile.RunsElsewhere(cfg); refused != "" {
		return Probe{}, &ProbeError{Err: errors.New(refused), Class: "config_rejected"}
	}
	if issues := m.Attacks(cfg, name, raw, values); len(issues) > 0 {
		return Probe{}, &ProbeError{Err: errors.New(strings.Join(issues, " ")), Class: "config_rejected"}
	}
	p := m.pool(cfg)
	srv := m.probeServer(p, cfg, name, extension, raw, connectTimeout, loginTimeout, values)
	waitTimeout := max(srv.spec.ConnectTimeout, srv.spec.LoginTimeout)
	connectCtx, cancel := context.WithTimeout(ctx, waitTimeout)
	defer cancel()
	err := srv.start(connectCtx)
	defer srv.shutdown()
	var result Probe
	srv.mu.Lock()
	result.Initialized = srv.result != nil
	srv.mu.Unlock()
	if err != nil {
		if errors.Is(connectCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			err = &slowConnect{fmt.Sprintf("Connecting to MCP server %s exceeded its %s connection timeout and was stopped. Any sign-in "+
				"also counts toward the OAuth timeout.", name, strs.Span(waitTimeout))}
		}
		return result, &ProbeError{Err: errors.New(srv.spec.unrendered(mcp.Redact(describe(err)))), Class: failureClass(err), cause: err}
	}
	_, session, _ := srv.snapshot()
	listed := summarize(srv)
	result.Tools, result.SchemaChars = listed.Tools, listed.SchemaChars
	srv.mu.Lock()
	caps := srv.result.Capabilities
	srv.mu.Unlock()
	if srv.spec.Prompts && (caps == nil || caps.Prompts != nil) {
		if prompts, err := session.ListPrompts(connectCtx); err == nil {
			n := len(prompts)
			result.Prompts = &n
		}
	}
	if srv.spec.Resources && (caps == nil || caps.Resources != nil) {
		if resources, err := session.ListResources(connectCtx); err == nil {
			n := len(resources)
			result.Resources = &n
		}
	}
	return result, nil
}

func (m *Servers) probeServer(p *pool, cfg *config.Config, name, extension string, raw map[string]any,
	connectTimeout, loginTimeout time.Duration, values map[string]string) *server {
	s := parseSpecWith(p.cfg, name, raw, p.workspaceDir(), values)
	s.Extension = extension
	// A bundled server fails the probe with a clear message when its desktop application is missing or stopped.
	if entry, ok := m.bundled(cfg, name); ok && extension != "" && entry.Extension == extension {
		s.Unavailable = entry.Unavailable
	}
	if connectTimeout > 0 {
		s.ConnectTimeout = connectTimeout
	} else if raw["connect_timeout"] == nil {
		s.ConnectTimeout = 30 * time.Second
	}
	if loginTimeout > 0 {
		s.ConnectTimeout = cmp.Or(s.ConnectTimeout, 30*time.Second)
		s.LoginTimeout = loginTimeout
	}
	srv := newServer(p, s)
	srv.probe = true
	return srv
}

// summarize lists every tool a connected server offers, with its behavior hints, whether the server's tool filter lets the agent use it,
// and the characters its schema and description add.
func summarize(srv *server) Probe {
	result := Probe{SchemaChars: map[string]int{}, Initialized: true}
	s := srv.currentSpec()
	for _, t := range srv.offered() {
		result.Tools = append(result.Tools, Summary{Name: t.Name, Description: t.Description, Hints: t.Annotations, On: s.allows(t.Name)})
		result.SchemaChars[t.Name] = len(fmt.Sprint(schema.Make(t.InputSchema).Parameters)) + len(t.Description)
	}
	return result
}

// slowConnect wraps a connection timeout with a user-facing error message.
type slowConnect struct{ msg string }

func (e *slowConnect) Error() string { return e.msg }

func (e *slowConnect) Unwrap() error { return context.DeadlineExceeded }

// ProbeError describes a failed probe with redacted details and a failure classification.
type ProbeError struct {
	Err   error
	Class string
	cause error
}

func (e *ProbeError) Error() string { return e.Err.Error() }

func (e *ProbeError) Unwrap() error { return e.cause }

// failureClass classifies a probe error into config_invalid, auth_required, server_start_failed, missing_credentials, or connect_failed.
func failureClass(err error) string {
	switch {
	case errors.As(err, new(*mcp.InvalidURLError)):
		return "config_invalid"
	case mcp.AuthFailure(err), errors.As(err, new(*mcp.HTTPStatusError)) && (statusOf(err) == 401 || statusOf(err) == 403):
		return "auth_required"
	case missing(err) != "", errors.As(err, new(*abiError)):
		return "server_start_failed"
	case errors.As(err, new(*unavailable)):
		return "app_unavailable"
	case errors.As(err, new(*unsetError)):
		return "missing_credentials"
	}
	return "connect_failed"
}

func statusOf(err error) int {
	if status, ok := errors.AsType[*mcp.HTTPStatusError](err); ok {
		return status.Status
	}
	return 0
}

// NextStep returns a recovery instruction for a failed server probe.
func NextStep(name string, err error) string {
	switch class := failureClass(err); {
	case class == "auth_required":
		return "The server rejected authentication. Sign in to " + name + " again."
	case errors.As(err, new(*abiError)):
		return "Once it is rebuilt, test " + name + " again."
	case errors.As(err, new(*unavailable)):
		return "Once that is done, test " + name + " again."
	case missing(err) != "" || strings.Contains(err.Error(), notFound):
		return "Install the missing program, or set its full path as the command for " + name + "."
	}
	return "Verify that the server runs and that its URL or command is correct, then test " + name + " again."
}

// Signin tracks an in-progress OAuth sign-in flow by ID.
type Signin struct {
	ID     string
	Server string
	// Target profile for this sign-in.
	Profile string
	Login   *mcp.Login
	// Closed when sign-in finishes, with Err nil on success.
	Done  chan struct{}
	Err   error
	Tools int
	// Tools the server listed once the sign-in finished.
	Listed []Summary
	// True if the flow completed without returning an OAuth token.
	NoToken bool
	// True when saved tokens still worked, so the sign-in finished with no browser step.
	Reused bool
	// Why tool discovery failed after the server accepted the authorization, which is kept.
	Discovery string
	// Server specification used to restore unexpanded variable names in error messages.
	spec *spec
	// Orders a cancel against the commit, so an attempt is either canceled with nothing kept or committed with everything kept.
	guard              sync.Mutex
	committed, stopped bool
	// Token files from before this attempt, or from before the still-running attempt it replaced.
	backup map[string][]byte
}

// errReplaced ends a sign-in that a newer sign-in for the same server replaced.
var errReplaced = errors.New("A newer sign-in for this server replaced this one.")

// errStopped reports a commit refused because the sign-in was canceled first.
var errStopped = errors.New("The sign-in was canceled before it finished, so nothing from it was kept.")

// Cancel stops the sign-in unless it has already committed. It reports whether it had committed, in which case the authorization stays.
func (s *Signin) Cancel(err error) bool {
	s.guard.Lock()
	if s.committed {
		s.guard.Unlock()
		return true
	}
	s.stopped = true
	s.guard.Unlock()
	s.Login.Fail(err)
	return false
}

// commit runs keep and marks the sign-in committed, unless a cancel came first.
func (s *Signin) commit(keep func() error) error {
	s.guard.Lock()
	defer s.guard.Unlock()
	if s.stopped {
		return errStopped
	}
	if keep != nil {
		if err := keep(); err != nil {
			return err
		}
	}
	s.committed = true
	return nil
}

// signing configures one sign-in flow.
type signing struct {
	// "browser" or "device", or empty for the server's own choice.
	flow string
	// Persists an install's configuration once tokens arrive, under the same guard as a cancel.
	commit func() error
	// Connect with saved tokens that still work, with no browser step. Connection prompts set it, and an RPC caller waits for a link
	// instead.
	reuse bool
	// Loopback redirect the client receives the browser callback on, already validated.
	redirect string
	// An install's setup values, which fill the configuration's ${NAME} references for this attempt only, before anything is saved.
	values map[string]string
	// Extension that brings the server, whose own token folder the sign-in writes, or empty for a server of the profile.
	owner string
}

// Reason returns a redacted failure message with unexpanded variable references, or empty on success.
func (s *Signin) Reason() string {
	if s.Err == nil {
		return ""
	}
	return s.spec.unrendered(mcp.Redact(s.Err.Error()))
}

// Prepared waits up to prepareWait for the sign-in to produce a browser link or device code, finish on its own, or fail.
// When the sign-in finishes without needing a link, Prepared returns empty strings and nil on success or the failure error.
func (s *Signin) Prepared(ctx context.Context) (link, code string, err error) {
	linkCtx, cancelLink := context.WithTimeout(ctx, prepareWait)
	stopLink := make(chan struct{})
	go func() {
		select {
		case <-s.Done:
			cancelLink()
		case <-linkCtx.Done():
		case <-stopLink:
		}
	}()
	link, code, err = s.Login.Link(linkCtx)
	close(stopLink)
	timedOut := errors.Is(linkCtx.Err(), context.DeadlineExceeded)
	cancelLink()
	if err == nil {
		return link, code, nil
	}
	select {
	case <-s.Done:
		if s.Err != nil {
			return "", "", errors.New(s.Reason())
		}
		return "", "", nil
	default:
	}
	if ctx.Err() != nil {
		s.Cancel(errors.New("Sign-in canceled."))
		return "", "", ctx.Err()
	}
	if !timedOut {
		select {
		case <-s.Done:
			if s.Err != nil {
				return "", "", errors.New(s.Reason())
			}
			return "", "", nil
		case <-ctx.Done():
			return "", "", ctx.Err()
		}
	}
	late := fmt.Errorf("The sign-in link did not appear within %s.", strs.Span(prepareWait))
	s.Cancel(late)
	return "", "", late
}

// Login starts a new sign-in flow for a configured server and reconnects it on completion. Redirect, when set, is a loopback URL the
// client receives the browser callback on. A remote server with no sign-in method set up signs in with OAuth and keeps that setting once
// the sign-in succeeds.
func (m *Servers) Login(cfg *config.Config, name, flow, redirect string) (*Signin, error) {
	s, ok := m.pool(cfg).spec(name)
	if !ok {
		return nil, fmt.Errorf("No MCP server named %q exists. Send /mcp to list this profile's servers.", name)
	}
	raw, commit, err := m.adopted(cfg, s)
	if err != nil {
		return nil, err
	}
	if redirect != "" {
		valid, err := mcp.ClientRedirect(redirect)
		if err != nil {
			return nil, err
		}
		redirect = valid
	}
	return m.loginWith(cfg, name, raw, signing{flow: flow, redirect: redirect, commit: commit, owner: s.Extension})
}

// adopted returns the settings a sign-in to the configured server s runs with, and what keeps them once it succeeds. A remote server
// with no sign-in method set up adopts OAuth for the attempt, saved into the profile's own server once it succeeds; a server an extension
// brings keeps its settings in the extension, where the tokens saved for it alone say that it signs in with OAuth. A server set up to sign
// in another way keeps that method and is refused.
func (m *Servers) adopted(cfg *config.Config, s *spec) (map[string]any, func() error, error) {
	if s.Auth == "oauth" {
		return s.Raw, nil, nil
	}
	if s.Auth != "" || len(table(s.Raw["headers"])) > 0 || len(stringList(s.Raw["headers"])) > 0 {
		return nil, nil, fmt.Errorf("MCP server %s is set up to sign in another way, not with OAuth. Have it sign in with OAuth with /mcp "+
			"connect %s signin <url>, then sign in again.", s.Name, s.Name)
	}
	raw := maps.Clone(s.Raw)
	raw["auth"] = "oauth"
	if s.Extension != "" || m.Stored(cfg, s.Name) == nil {
		return raw, nil, nil
	}
	return raw, func() error {
		issues, err := m.Save(cfg, s.Name, raw)
		if err == nil && len(issues) > 0 {
			err = errors.New(strings.Join(issues, " "))
		}
		return err
	}, nil
}

// LoginWith starts a sign-in flow using the provided raw settings instead of stored configuration. A server an extension brings stays
// that extension's: its sign-in keeps to the server's own site and lands in the extension's token folder.
func (m *Servers) LoginWith(cfg *config.Config, name string, raw map[string]any, flow, redirect string) (*Signin, error) {
	if redirect != "" {
		valid, err := mcp.ClientRedirect(redirect)
		if err != nil {
			return nil, err
		}
		redirect = valid
	}
	return m.loginWith(cfg, name, raw, signing{flow: flow, redirect: redirect, owner: m.pool(cfg).bundler(name)})
}

// loginWith runs a sign-in flow and invokes the commit once tokens are obtained, restoring the previous tokens on failure. A newer
// sign-in for the same server cancels an older one still waiting on the browser and inherits its backup, so a rollback returns to the
// state from before either of them.
func (m *Servers) loginWith(cfg *config.Config, name string, raw map[string]any, opts signing) (*Signin, error) {
	// A profile marked as running elsewhere clears no token and contacts no server.
	if refused := profile.RunsElsewhere(cfg); refused != "" {
		return nil, errors.New(refused)
	}
	p := m.pool(cfg)
	// The client receives the browser callback only when its redirect replaced the server's: an OAuth client that pins its redirect port
	// keeps that redirect, and the listener here receives it.
	byClient := false
	if opts.redirect != "" {
		raw, byClient = redirected(raw, opts.redirect)
	}
	s := parseSpec(p.cfg, name, raw, p.workspaceDir())
	s.Extension = opts.owner
	if !s.remote() {
		return nil, fmt.Errorf("MCP server %s runs locally without a URL, so it does not support sign-in.", name)
	}
	if s.Auth != "oauth" {
		return nil, fmt.Errorf("MCP server %s does not use OAuth. Have it sign in with OAuth with /mcp connect %s signin <url> first.", name,
			name)
	}
	flow := cmp.Or(opts.flow, s.OAuth.Flow)
	if flow != "browser" && flow != "device" {
		return nil, errors.New("The server's sign-in flow setting (oauth.flow) must be browser or device.")
	}
	signin := &Signin{ID: strs.Random(8), Server: name, Profile: p.cfg.Profile(), Login: mcp.NewLogin(), Done: make(chan struct{}), spec: s}
	if byClient && flow == "browser" {
		signin.Login.ByClient()
	}
	key := [2]string{signin.Profile, name}
	m.signingMu.Lock()
	older := m.signing[key]
	m.signing[key] = signin
	m.signingMu.Unlock()
	if older != nil {
		select {
		case <-older.Done:
		default:
			older.guard.Lock()
			signin.backup = older.backup
			older.guard.Unlock()
			older.Cancel(errReplaced)
		}
	}
	m.logins.Store(signin.ID, signin)
	go func() {
		defer close(signin.Done)
		defer func() {
			m.signingMu.Lock()
			if m.signing[key] == signin {
				delete(m.signing, key)
			}
			m.signingMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(m.ctx, max(s.ConnectTimeout, s.OAuth.Timeout+15*time.Second))
		defer cancel()
		go func() {
			select {
			case <-signin.Login.Ended():
				cancel()
			case <-ctx.Done():
			}
		}()
		signin.Err = m.signIn(ctx, p, s, raw, flow, signin, opts)
		if signin.Err != nil {
			signin.Login.Fail(signin.Err)
		}
		time.AfterFunc(10*time.Minute, func() { m.logins.Delete(signin.ID) })
	}()
	return signin, nil
}

// redirected returns a copy of raw whose OAuth redirect is the client's and true, or raw unchanged and false when the server's OAuth
// client pins a redirect port.
func redirected(raw map[string]any, redirect string) (map[string]any, bool) {
	oauth, _ := raw["oauth"].(map[string]any)
	if oauth["client_id"] != nil && oauth["redirect_port"] != nil {
		return raw, false
	}
	out := maps.Clone(raw)
	settings := maps.Clone(oauth)
	if settings == nil {
		settings = map[string]any{}
	}
	settings["redirect_uri"] = redirect
	out["oauth"] = settings
	return out, true
}

// active reports whether signin is still the newest sign-in for its server, which alone may write the token files.
func (m *Servers) active(signin *Signin) bool {
	m.signingMu.Lock()
	defer m.signingMu.Unlock()
	return m.signing[[2]string{signin.Profile, signin.Server}] == signin
}

// reuse connects with the tokens already saved, with no browser step and no consent. Any failure falls through to the interactive flow,
// which replaces the grant.
func (m *Servers) reuse(ctx context.Context, p *pool, s *spec, raw map[string]any, signin *Signin, opts signing) bool {
	if !p.storeOf(s.Name, s.Extension).HasTokens() {
		return false
	}
	p.forgetProvider(s.Name)
	probe, err := m.probe(ctx, p.cfg, s.Name, s.Extension, raw, 30*time.Second, opts.values)
	if err != nil {
		log.Debug().Str("server", s.Name).Err(err).Msg("saved MCP authorization was not usable")
		return false
	}
	if err := signin.commit(opts.commit); err != nil {
		return false
	}
	signin.Tools, signin.Listed, signin.Reused = len(probe.Tools), probe.Tools, true
	m.reconnect(p, s.Name)
	return true
}

// reconnect drops the cached provider and wakes the server, or starts discovery when the pool does not hold it.
func (m *Servers) reconnect(p *pool, name string) {
	p.forgetProvider(name)
	p.mu.Lock()
	srv := p.servers[name]
	p.mu.Unlock()
	if srv == nil || !srv.signal() {
		p.discover("")
	}
}

func (m *Servers) signIn(ctx context.Context, p *pool, s *spec, raw map[string]any, flow string, signin *Signin, opts signing) error {
	if opts.reuse && m.reuse(ctx, p, s, raw, signin, opts) {
		return nil
	}
	store := p.storeOf(s.Name, s.Extension)
	signin.guard.Lock()
	if signin.backup == nil {
		signin.backup = store.Snapshot()
	}
	snapshot := signin.backup
	signin.guard.Unlock()
	// A newer sign-in for the same server owns the token files, so an older one never writes over them.
	undo := func(err error) error {
		if !m.active(signin) {
			return err
		}
		if restore := store.Restore(snapshot); restore != nil {
			return errors.Join(err, restore)
		}
		return err
	}
	p.forgetProvider(s.Name)
	if flow == "device" {
		provider, err := p.provider(s, mcp.HTTPOptions{URL: s.URL, Strict: s.Strict, SSLVerify: s.SSLVerify, ClientCert: s.ClientCert, ClientKey: s.ClientKey,
			Passphrase: s.Passphrase, ConnectTimeout: s.ConnectTimeout, Server: s.Name, Env: p.cfg.Getenv})
		if err != nil {
			return err
		}
		if err := provider.LoginDevice(ctx, signin.Login.ShowDevice); err != nil {
			return undo(err)
		}
	} else if err := store.Remove(true); err != nil {
		return fmt.Errorf("Could not clear previous credentials: %w", err)
	}
	p.forgetProvider(s.Name)
	probe, err := m.probeWith(mcp.InteractiveLogin(ctx, signin.Login), p.cfg, s.Name, s.Extension, raw, 0,
		max(s.ConnectTimeout, s.OAuth.Timeout+15*time.Second), opts.values)
	// A failure after the handshake keeps the authorization and reports why discovery failed; one before it rolls back.
	if err != nil && !(probe.Initialized && store.HasTokens()) {
		if humanized, ok := mcp.HumanizeRegistration(s.Name, err.Error(), p.signin(s).ClientName); ok {
			return undo(errors.New(humanized))
		}
		// A bare connection failure, such as "Not Found", says nothing about which server or what to check.
		if failed, ok := errors.AsType[*ProbeError](err); ok && failed.Class == "connect_failed" && !strings.Contains(err.Error(), s.Name) {
			return undo(fmt.Errorf("Could not connect to %s (%s). Check its URL and that this machine can reach it.", s.Name,
				strings.TrimSuffix(err.Error(), ".")))
		}
		return undo(err)
	}
	if err != nil {
		signin.Discovery = s.unrendered(mcp.Redact(err.Error()))
	}
	signin.Tools, signin.Listed = len(probe.Tools), probe.Tools
	if !store.HasTokens() {
		signin.NoToken = true
		return undo(errors.New("The server did not return an OAuth token, so sign-in did not finish. Providers such as Google Drive and " +
			"Atlassian require an OAuth client that you create there. Enter its ID and secret in the server's client_id and " +
			"client_secret sign-in settings (tools.mcp.servers." + s.Name + ".oauth)."))
	}
	if err := signin.commit(opts.commit); err != nil {
		return undo(err)
	}
	if signin.Discovery == "" {
		m.reconnect(p, s.Name)
	}
	return nil
}

// Signin returns an active sign-in by profile and ID. One that finished is not active, so a pasted address or a cancel for it finds no
// sign-in, though it stays listed a while after it finished.
func (m *Servers) Signin(profile, id string) (*Signin, bool) {
	value, ok := m.logins.Load(id)
	if !ok || value.(*Signin).Profile != profile {
		return nil, false
	}
	signin := value.(*Signin)
	select {
	case <-signin.Done:
		return nil, false
	default:
	}
	return signin, true
}

// Offered describes a server tool exposed to the model and extensions.
type Offered struct {
	Server, Tool, Name, Title, About string
	ReadOnly                         bool
}

// Offers returns the filtered tools currently offered by a connected server.
func (m *Servers) Offers(cfg *config.Config, name string) []Offered {
	p := m.pool(cfg)
	p.mu.Lock()
	srv := p.servers[name]
	p.mu.Unlock()
	if srv == nil {
		return nil
	}
	s := srv.currentSpec()
	var out []Offered
	for _, t := range srv.offered() {
		if t == nil || !s.allows(t.Name) {
			continue
		}
		out = append(out, Offered{Server: name, Tool: t.Name, Name: ToolName(name, t.Name), Title: toolTitle(t), About: toolAbout(s, t),
			ReadOnly: t.ReadOnly()})
	}
	return out
}

// ServerTools returns the registered tool names for a server.
func (m *Servers) ServerTools(cfg *config.Config, name string) []string {
	p := m.pool(cfg)
	var out []string
	for _, def := range p.definitions() {
		if def.Toolset == "mcp-"+name {
			out = append(out, def.Name)
		}
	}
	return out
}
