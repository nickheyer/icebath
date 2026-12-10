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

// How one server of a profile stands, for the screens and commands
type Status struct {
	Name      string
	Transport string
	// connected, configured, connecting, failed, lazy, disabled or recycled
	State string
	Error string
	Tools int
	// Settings as kept
	Raw     map[string]any
	Enabled bool
	// Extension that ships it, empty for one the profile sets up
	Extension string
	OAuth     bool
	SignedIn  bool
	// Values its settings name as ${NAME}, and those of them that are not set
	Reads       []string
	Missing     []string
	Sampling    map[string]int
	Elicitation map[string]int
}

// File the servers of the profile of the settings write what they say on their error stream to
func LogPath(cfg *config.Config) string {
	return logPath(cfg.ProfileDir(cfg.Profile()))
}

// Every server the profile has with how it stands, by name. Nothing connects for it
func (m *Manager) Status(cfg *config.Config) []Status {
	p := m.pool(cfg)
	return p.status(keptValues(p.cfg))
}

// Names of the values the profile keeps for its servers to read, sorted, never their text, and every server it has with how it stands, the
// values read once for both
func (m *Manager) Listing(cfg *config.Config) ([]string, []Status) {
	p := m.pool(cfg)
	values := table(p.cfg.Get(mcpconfig.Values))
	return keptNames(values), p.status(func() map[string]any { return values })
}

// Every server the profile has with how it stands, by name: its servers table read once, both for the servers that run and for those left
// out, and every server rendered with the values given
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

// Value under a dotted path of a table, nil when there is none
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

// What a reload changed
type Reload struct {
	Reconnected, Added, Removed, Failed []string
	Tools, Servers                      int
}

// Stops every server of the profile and connects those the settings now want again, then tells the open sessions of the profile what
// changed
func (m *Manager) Reload(ctx context.Context, cfg *config.Config) Reload {
	p := m.pool(cfg)
	p.mu.Lock()
	before := slices.Sorted(maps.Keys(p.servers))
	p.mu.Unlock()
	p.close()
	p.mu.Lock()
	p.cooldown, p.strikes, p.failures = map[string]time.Time{}, map[string]int{}, map[string]string{}
	// A pass still running stops at the close, or started since and connects the servers the fresh pass then leaves to it, so the reload
	// waits for both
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
	// The sessions of the profile take their tools whole at their next turn, every byte a server changed included, and every check of a
	// tool counts as asked again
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
	// Both lists are sorted, so each is searched by halves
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
	// The note tells what the reload changed with what earlier changes left untold, and is told even when nothing changed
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

// Times the servers of the profile were loaded again from scratch, after which a session of the profile takes its tools whole
func (m *Manager) Reloads(profile string) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reloads[profile]
}

// Tool a probe found
type Summary struct {
	Name        string
	Description string
}

// What a probe found
type Probe struct {
	Tools []Summary
	// Prompts and resources the server lists, nil when it lists none or offers none
	Prompts, Resources *int
	// Characters of each tool's schema as the model sees it
	SchemaChars map[string]int
	// It answered the handshake
	Initialized bool
}

// Connects a server once with the settings given, lists what it offers and disconnects, registering nothing. A sign in it needs goes to the
// signer of the context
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
			err = &slowConnect{fmt.Sprintf("Connecting to the MCP server %s took longer than %s, its time limit to connect, so it stopped. A sign-in "+
				"counts against the OAuth timeout as well.", name, strs.Span(s.ConnectTimeout))}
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

// Failed probe: its message with credentials redacted, and the class of the failure
// A connect that ran past its time limit, said for a person and still a deadline to whoever checks
type slowConnect struct{ msg string }

func (e *slowConnect) Error() string { return e.msg }

func (e *slowConnect) Unwrap() error { return context.DeadlineExceeded }

type ProbeError struct {
	Err   error
	Class string
	cause error
}

func (e *ProbeError) Error() string { return e.Err.Error() }

func (e *ProbeError) Unwrap() error { return e.cause }

// Class of a failed probe: config_invalid, auth_required, server_start_failed or connect_failed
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

// The one command that fixes a failed probe: sign in, the missing command, or a check
func NextStep(name string, err error) string {
	switch class := failureClass(err); {
	case class == "auth_required":
		return "The server turned down the sign-in, so sign in to " + name + " again."
	case errors.As(err, new(*abiError)):
		return "Once it is rebuilt, test " + name + " again."
	case missing(err) != "" || strings.Contains(err.Error(), notFound):
		return "Install that program, or set its full path as " + name + "'s command."
	}
	return "Check that the server runs and that its address or command is right, then test " + name + " again."
}

// Sign in to a server in progress, reached by its id
type Signin struct {
	ID     string
	Server string
	// Profile whose server it signs in to, the only one whose requests may answer it
	Profile string
	Login   *mcp.Login
	// Closed once it ended. Err why it failed, nil when it succeeded
	Done  chan struct{}
	Err   error
	Tools int
	// The sign in ran, yet no token came back
	NoToken bool
	// Settings of the server it signs in to, which what is said of a failure names the references of as written
	spec *spec
}

// Why the sign in failed in a sentence, credentials masked and the server's references named as written, never the values they stand for;
// empty when it did not fail
func (s *Signin) Reason() string {
	if s.Err == nil {
		return ""
	}
	return s.spec.unrendered(mcp.Redact(s.Err.Error()))
}

// Signs in to a server again from scratch, in the browser or on another device, then reconnects it. The link waits on the sign in's Login
func (m *Manager) Login(cfg *config.Config, name, flow string) (*Signin, error) {
	p := m.pool(cfg)
	s, ok := p.spec(name)
	if !ok {
		return nil, fmt.Errorf("No MCP server is called “%s”. Your servers are in /mcp.", name)
	}
	return m.loginWith(cfg, name, s.Raw, flow, nil)
}

// Signs in to a server of the settings given in place of the kept ones, for a server not saved yet
func (m *Manager) LoginWith(cfg *config.Config, name string, raw map[string]any, flow string) (*Signin, error) {
	return m.loginWith(cfg, name, raw, flow, nil)
}

// Signs in to a server of the settings given, which commit keeps once a token came. A sign in that ends without one undoes what it wrote
func (m *Manager) loginWith(cfg *config.Config, name string, raw map[string]any, flow string, commit func() error) (*Signin, error) {
	p := m.pool(cfg)
	s := parseSpec(p.cfg, name, raw, p.workspaceDir())
	if !s.remote() {
		return nil, fmt.Errorf("The MCP server %s runs on this computer and has no address, so it has no sign-in.", name)
	}
	if s.Auth != "oauth" {
		return nil, fmt.Errorf("The MCP server %s is reached at an address with no sign-in. Set its Connection to An address with sign-in on "+
			"its page in /mcp first.", name)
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
		return fmt.Errorf("Could not remove the server's earlier sign-in: %w", err)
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
		return undo(errors.New("The server answered without a sign-in token, so the sign-in did not finish. Providers such as Google Drive and " +
			"Atlassian need an OAuth client that you create there. Enter its ID and secret as Client and Secret under Advanced, then Sign-in, on " +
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

// Sign in of the id to a server of the profile, false when there is none
func (m *Manager) Signin(profile, id string) (*Signin, bool) {
	value, ok := m.logins.Load(id)
	if !ok || value.(*Signin).Profile != profile {
		return nil, false
	}
	return value.(*Signin), true
}

// A tool of a server as another feature lists it, such as an extension that calls it: its own name, the name the model calls it by, what a
// person calls it and what it does, and whether the server marks it read-only
type Offered struct {
	Server, Tool, Name, Title, About string
	ReadOnly                         bool
}

// Tools of the server of the profile it offers now, its filter applied. None for a server that is not connected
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

// Names of the tools of the server the model sees now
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
