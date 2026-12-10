package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/internal/tools/schema"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
func (m *Manager) Status(cfg *config.Config) []Status {
	p := m.pool(cfg)
	return p.status(keptValues(p.cfg))
}

// Listing returns the sorted variable names configured for the profile and the status of each server.
func (m *Manager) Listing(cfg *config.Config) ([]string, []Status) {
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
			OAuth: s.Auth == "oauth", SignedIn: s.Auth == "oauth" && p.store(name).HasTokens()}
		for path := range s.Missed {
			for _, m := range reference.FindAllStringSubmatch(fmt.Sprint(lookupPath(s.Raw, path)), -1) {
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
	Tools, Servers                      int
}

// Reload stops all servers in the profile, reconnects enabled servers, and notifies active sessions.
func (m *Manager) Reload(ctx context.Context, cfg *config.Config) Reload {
	p := m.pool(cfg)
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
	for _, pass := range append(passes, p.discover("")) {
		select {
		case <-pass.done:
		case <-ctx.Done():
		}
	}
	// Advance the reload counter and force tool checks to re-evaluate on the next turn.
	m.mu.Lock()
	m.reloads[p.profile]++
	m.mu.Unlock()
	if m.tools != nil {
		m.tools.Reprobe()
	}
	var r Reload
	p.mu.Lock()
	var after []string
	for name, srv := range p.servers {
		if srv.available() {
			after = append(after, name)
		}
	}
	p.mu.Unlock()
	sort.Strings(after)
	// Both lists are sorted, so binary search suffices.
	for _, name := range after {
		if _, had := slices.BinarySearch(before, name); had {
			r.Reconnected = append(r.Reconnected, name)
		} else {
			r.Added = append(r.Added, name)
		}
	}
	for _, name := range before {
		if _, has := slices.BinarySearch(after, name); !has {
			r.Removed = append(r.Removed, name)
		}
	}
	r.Servers = len(after)
	r.Tools = len(p.definitions())
	for _, status := range m.Status(cfg) {
		if status.Enabled && (status.State == "failed" || status.State == "configured") {
			r.Failed = append(r.Failed, status.Name)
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
	return r
}

// Reloads returns the number of full reloads completed for the profile.
func (m *Manager) Reloads(profile string) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reloads[profile]
}

// Summary describes a tool discovered by a server probe.
type Summary struct {
	Name        string
	Description string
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

// Probe connects to a server once to inspect its tools, prompts, and resources without registering it.
func (m *Manager) Probe(ctx context.Context, cfg *config.Config, name string, raw map[string]any, connectTimeout time.Duration, values map[string]string) (Probe, error) {
	if issues := m.Attacks(cfg, name, raw, values); len(issues) > 0 {
		return Probe{}, &ProbeError{Err: errors.New(strings.Join(issues, " ")), Class: "config_rejected"}
	}
	p := m.pool(cfg)
	s := parseSpecWith(p.cfg, name, raw, p.workspaceDir(), values)
	if connectTimeout > 0 {
		s.ConnectTimeout = connectTimeout
	} else if raw["connect_timeout"] == nil {
		s.ConnectTimeout = 30 * time.Second
	}
	srv := newServer(p, s)
	srv.probe = true
	connectCtx, cancel := context.WithTimeout(ctx, s.ConnectTimeout)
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
				"also counts toward the OAuth timeout.", name, strs.Span(s.ConnectTimeout))}
		}
		return result, &ProbeError{Err: errors.New(s.unrendered(mcp.Redact(describe(err)))), Class: failureClass(err), cause: err}
	}
	_, session, _ := srv.snapshot()
	listed := srv.offered()
	result.SchemaChars = map[string]int{}
	for _, t := range listed {
		result.Tools = append(result.Tools, Summary{Name: t.Name, Description: t.Description})
		result.SchemaChars[t.Name] = len(fmt.Sprint(schema.Make(t.InputSchema).Parameters)) + len(t.Description)
	}
	srv.mu.Lock()
	caps := srv.result.Capabilities
	srv.mu.Unlock()
	if s.Prompts && (caps == nil || caps.Prompts != nil) {
		if prompts, err := session.ListPrompts(connectCtx); err == nil {
			n := len(prompts)
			result.Prompts = &n
		}
	}
	if s.Resources && (caps == nil || caps.Resources != nil) {
		if resources, err := session.ListResources(connectCtx); err == nil {
			n := len(resources)
			result.Resources = &n
		}
	}
	return result, nil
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
	// True if the flow completed without returning an OAuth token.
	NoToken bool
	// Server specification used to restore unexpanded variable names in error messages.
	spec *spec
}

// Reason returns a redacted failure message with unexpanded variable references, or empty on success.
func (s *Signin) Reason() string {
	if s.Err == nil {
		return ""
	}
	return s.spec.unrendered(mcp.Redact(s.Err.Error()))
}

// Login starts a new sign-in flow for a configured server and reconnects it on completion.
func (m *Manager) Login(cfg *config.Config, name, flow string) (*Signin, error) {
	p := m.pool(cfg)
	s, ok := p.spec(name)
	if !ok {
		return nil, fmt.Errorf("No MCP server named %q exists. Check your servers in /mcp.", name)
	}
	return m.loginWith(cfg, name, s.Raw, flow, nil)
}

// LoginWith starts a sign-in flow using the provided raw settings instead of stored configuration.
func (m *Manager) LoginWith(cfg *config.Config, name string, raw map[string]any, flow string) (*Signin, error) {
	return m.loginWith(cfg, name, raw, flow, nil)
}

// loginWith runs a sign-in flow and invokes commit once tokens are obtained, restoring previous tokens on failure.
func (m *Manager) loginWith(cfg *config.Config, name string, raw map[string]any, flow string, commit func() error) (*Signin, error) {
	p := m.pool(cfg)
	s := parseSpec(p.cfg, name, raw, p.workspaceDir())
	if !s.remote() {
		return nil, fmt.Errorf("MCP server %s runs locally without a URL, so it does not support sign-in.", name)
	}
	if s.Auth != "oauth" {
		return nil, fmt.Errorf("MCP server %s does not use OAuth. Enable OAuth on its configuration page in /mcp first.", name)
	}
	flow = cmp.Or(flow, s.OAuth.Flow)
	if flow != "browser" && flow != "device" {
		return nil, errors.New("Approval under Advanced, then Sign-in, must be Browser or Code.")
	}
	signin := &Signin{ID: strs.Random(8), Server: name, Profile: p.cfg.Profile(), Login: mcp.NewLogin(), Done: make(chan struct{}), spec: s}
	m.logins.Store(signin.ID, signin)
	go func() {
		defer close(signin.Done)
		ctx, cancel := context.WithTimeout(context.Background(), max(s.ConnectTimeout, s.OAuth.Timeout+15*time.Second))
		defer cancel()
		go func() {
			select {
			case <-signin.Login.Ended():
				cancel()
			case <-ctx.Done():
			}
		}()
		signin.Err = m.signIn(ctx, p, s, raw, flow, signin, commit)
		if signin.Err != nil {
			signin.Login.Fail(signin.Err)
		}
		time.AfterFunc(10*time.Minute, func() { m.logins.Delete(signin.ID) })
	}()
	return signin, nil
}

func (m *Manager) signIn(ctx context.Context, p *pool, s *spec, raw map[string]any, flow string, signin *Signin, commit func() error) error {
	store := p.store(s.Name)
	snapshot := store.Snapshot()
	undo := func(err error) error {
		if commit != nil {
			if restore := store.Restore(snapshot); restore != nil {
				return errors.Join(err, restore)
			}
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
	probe, err := m.Probe(mcp.WithSigner(ctx, signin.Login), p.cfg, s.Name, raw, max(s.ConnectTimeout, s.OAuth.Timeout+15*time.Second), nil)
	if err != nil {
		if humanized, ok := mcp.HumanizeRegistration(s.Name, err.Error(), s.URL); ok {
			return undo(errors.New(humanized))
		}
		return undo(err)
	}
	signin.Tools = len(probe.Tools)
	if !store.HasTokens() {
		signin.NoToken = true
		return undo(errors.New("The server did not return an OAuth token, so sign-in did not finish. Providers such as Google Drive and " +
			"Atlassian require an OAuth client that you create there. Enter its ID and secret under Advanced > Sign-in on " +
			"the server's page in /mcp."))
	}
	if commit != nil {
		if err := commit(); err != nil {
			return undo(err)
		}
	}
	p.forgetProvider(s.Name)
	p.mu.Lock()
	srv := p.servers[s.Name]
	p.mu.Unlock()
	if srv == nil || !srv.signal() {
		p.discover("")
	}
	return nil
}

// Signin returns an active sign-in by profile and ID.
func (m *Manager) Signin(profile, id string) (*Signin, bool) {
	value, ok := m.logins.Load(id)
	if !ok || value.(*Signin).Profile != profile {
		return nil, false
	}
	return value.(*Signin), true
}

// Offered describes a server tool exposed to the model and extensions.
type Offered struct {
	Server, Tool, Name, Title, About string
	ReadOnly                         bool
}

// Offers returns the filtered tools currently offered by a connected server.
func (m *Manager) Offers(cfg *config.Config, name string) []Offered {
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
func (m *Manager) ServerTools(cfg *config.Config, name string) []string {
	p := m.pool(cfg)
	var out []string
	for _, def := range p.definitions() {
		if def.Toolset == "mcp-"+name {
			out = append(out, def.Name)
		}
	}
	return out
}
