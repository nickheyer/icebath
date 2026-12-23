package transport

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/acp"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Timeout for waiting on user completion during Codex sign-in.
const signingWait = 10 * time.Minute

// Standing summarizes the Codex binary, configured providers, directories, and live app servers for a profile.
type Standing struct {
	// Resolved binary path, version string, and any availability error message.
	Program string
	Version string
	Problem string
	// True when the binary is managed by the icebath package manager.
	Managed bool
	// Provider IDs configured to use the Codex app transport.
	Providers []string
	// Codex home directory and configured authentication mode.
	Folder string
	SignIn string
	// Running Codex app server processes for this profile.
	Live []Live
}

// Live describes one active Codex app server process for a session.
type Live struct {
	Session string
	Thread  string
	Model   string
	PID     int
	// True while a turn or external tool wait is active.
	Working bool
	// When the last turn or tool handover completed.
	Served time.Time
	// Compaction count, last request input tokens, and model context window size.
	Compactions int
	Tokens      int64
	Window      int64
}

// Standing inspects Codex app configuration, running servers, and optionally binary availability for cfg.
func (c *Codex) Standing(ctx context.Context, cfg *config.Config, look bool) Standing {
	standing := Standing{Providers: c.Providers(cfg), Folder: c.folder(cfg), SignIn: cfg.GetString(codexappconfig.SignIn)}
	for _, t := range c.threadsOf(cfg.Profile()) {
		t.mu.Lock()
		if t.prog != nil && t.prog.Alive() {
			standing.Live = append(standing.Live, Live{Session: t.session, Thread: t.id, Model: t.model, PID: t.prog.PID(), Working: t.turn != "",
				Served: t.used, Compactions: t.compactions, Tokens: t.lastInput, Window: t.window})
		}
		t.mu.Unlock()
	}
	slices.SortFunc(standing.Live, func(a, b Live) int { return strings.Compare(a.Session, b.Session) })
	if !look {
		return standing
	}
	command, err := c.find(ctx, cfg, false)
	if err != nil {
		standing.Problem = quoted(cfg, err.Error())
		return standing
	}
	standing.Program = command
	if installed, err := c.packages.Host().Installed(codexappconfig.Name, true); err == nil && installed != nil && installed.Binary == command {
		standing.Managed = true
	}
	version, err := c.release(ctx, cfg, command)
	if !version.Zero() {
		standing.Version = version.String()
	}
	if err != nil {
		standing.Problem = quoted(cfg, err.Error())
	}
	return standing
}

// Running returns the total count of live Codex app server processes across all profiles.
func (c *Codex) Running() int {
	running := 0
	for _, t := range c.threadsOf("") {
		t.mu.Lock()
		if t.prog != nil && t.prog.Alive() {
			running++
		}
		t.mu.Unlock()
	}
	return running
}

// Providers returns provider IDs in cfg configured to use the Codex app transport.
func (c *Codex) Providers(cfg *config.Config) []string {
	var names []string
	for _, instance := range c.providers.Instances(cfg) {
		if instance.Spec.Mode == provider.ModeCodexAppServer {
			names = append(names, instance.ID)
		}
	}
	return names
}

// Folder returns the resolved Codex home directory for cfg.
func (c *Codex) Folder(cfg *config.Config) string {
	return c.folder(cfg)
}

// Log returns the Codex app server stderr log path for cfg.
func Log(cfg *config.Config) string {
	return logPath(cfg)
}

// Reachable validates whether Codex can connect to route under the configured Sign-in mode.
func (c *Codex) Reachable(cfg *config.Config, route provider.Route) error {
	_, err := c.reaching(cfg, route)
	return err
}

// Unreachable reports whether mode is incompatible with Codex (which requires the OpenAI Responses API) and returns its display name.
func Unreachable(mode provider.APIMode) (string, bool) {
	switch mode {
	case provider.ModeAnthropicMessages:
		return "Anthropic messages", true
	case provider.ModeBedrockConverse:
		return "Bedrock Converse", true
	case provider.ModeGeminiNative:
		return "Gemini generateContent", true
	case provider.ModeACP:
		return "the Agent Client Protocol", true
	}
	return "", false
}

// modeKey returns the configuration key for a provider's API mode.
func modeKey(name string) string {
	return providerconfig.Key + "." + name + "." + providerconfig.APIMode
}

// Use enables or disables the Codex app transport for a provider in the profile or in a single session.
// Returns true if configuration changed, or false if the provider already used the requested mode.
func (c *Codex) Use(ctx context.Context, cfg *config.Config, name, session string, on bool) (bool, error) {
	instance, ok := c.providers.Instance(cfg, name)
	if !ok {
		return false, fmt.Errorf("Profile has no provider named %s. Check configured providers in /providers.", name)
	}
	key := modeKey(instance.ID)
	if session == "" {
		// Read base profile settings without session-level overrides.
		profile := cfg.In(cfg.Profile())
		held, ok := c.providers.Instance(profile, instance.ID)
		if !ok {
			return false, fmt.Errorf("%s is configured for this session only and not in the profile.",
				instance.Label())
		}
		if (held.Spec.Mode == provider.ModeCodexAppServer) == on {
			return false, nil
		}
		var value any
		if on {
			value = string(provider.ModeCodexAppServer)
		}
		if err := profile.Set(key, value); err != nil {
			return false, err
		}
		return true, nil
	}
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return false, err
	}
	record, err := owned(ctx, cfg, store, session)
	if err != nil {
		return false, err
	}
	running, _ := c.providers.Instance(sessions.Settings(c.config, record), instance.ID)
	if (running.Spec.Mode == provider.ModeCodexAppServer) == on {
		return false, nil
	}
	// Clear the session override when it matches what the session would inherit without an explicit setting.
	without := sessions.OverridesOf(record).Merge(map[string]any{key: nil}, nil).Layer()
	otherwise, _ := c.providers.Instance(c.config.In(record.GetProfile()).With(without), instance.ID)
	var value any
	if (otherwise.Spec.Mode == provider.ModeCodexAppServer) != on {
		value = ""
		if on {
			value = string(provider.ModeCodexAppServer)
		}
	}
	if _, err := store.Configure(ctx, session, map[string]any{key: value}, nil, false); err != nil {
		return false, err
	}
	return true, nil
}

// Session stores the effective config, working directory, and command-tool availability for a session.
type Session struct {
	Config   *config.Config
	Folder   string
	Commands bool
}

// Session loads the effective configuration, workspace directory, and command-tool flag for session.
func (c *Codex) Session(ctx context.Context, cfg *config.Config, session string) (Session, error) {
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return Session{}, err
	}
	record, err := owned(ctx, cfg, store, session)
	if err != nil {
		return Session{}, err
	}
	seated := Session{Config: sessions.Settings(c.config, record), Folder: record.GetDirectory()}
	env := &tools.Env{Config: seated.Config, Platform: cmp.Or(sessions.Surface(record), surface.Unstated)}
	if info, err := os.Stat(seated.Folder); err == nil && info.IsDir() {
		env.Cwd = seated.Folder
	}
	for _, def := range c.tools.Offered(env) {
		if def.Runs == tools.RunsCommands {
			seated.Commands = true
			break
		}
	}
	return seated, nil
}

// owned loads session and verifies it belongs to cfg's active profile.
func owned(ctx context.Context, cfg *config.Config, store sessions.Store, session string) (*sessionsv1.Session, error) {
	record, err := store.Get(ctx, session)
	if err == nil && record.GetProfile() != cfg.Profile() {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("Session %s was not found in profile %s. View active sessions in /sessions.",
			session, cfg.Profile()))
	}
	return record, err
}

// Install installs or updates the managed Codex binary via the package manager.
func (c *Codex) Install(ctx context.Context, cfg *config.Config) (string, error) {
	return c.packages.Host().Provide(ctx, cfg, codexappconfig.Name)
}

// errand handles notifications for short-lived app server processes (such as login completion).
type errand struct {
	signed chan appserver.LoginCompleted
}

func (e *errand) Notification(_ context.Context, method string, params json.RawMessage) {
	if method != appserver.NoticeLoginCompleted {
		return
	}
	var done appserver.LoginCompleted
	if json.Unmarshal(params, &done) == nil {
		select {
		case e.signed <- done:
		default:
		}
	}
}

func (e *errand) Request(_ context.Context, method string, _ json.RawMessage) (any, error) {
	return nil, acp.MethodNotFound(method)
}

// errand starts a short-lived app server for profile tasks using Codex's own directory and sign-in.
func (c *Codex) errand(ctx context.Context, cfg *config.Config) (*appserver.Program, *errand, error) {
	return c.errandIn(ctx, cfg, c.errandHome(cfg))
}

// errandHome returns and ensures the configured Codex directory when explicitly overridden so Codex startup succeeds.
func (c *Codex) errandHome(cfg *config.Config) string {
	if strings.TrimSpace(cfg.GetString(codexappconfig.Folder)) != "" {
		home := c.folder(cfg)
		os.MkdirAll(home, 0o700)
		return home
	}
	return ""
}

// errandIn starts a short-lived app server against home without installing Codex if missing.
func (c *Codex) errandIn(ctx context.Context, cfg *config.Config, home string) (*appserver.Program, *errand, error) {
	command, err := c.find(ctx, cfg, false)
	if err != nil {
		return nil, nil, err
	}
	return c.errandFrom(ctx, cfg, home, command)
}

// errandFrom launches and tracks a short-lived app server from command with home as CODEX_HOME.
func (c *Codex) errandFrom(ctx context.Context, cfg *config.Config, home, command string) (*appserver.Program, *errand, error) {
	if _, err := c.release(ctx, cfg, command); err != nil {
		return nil, nil, err
	}
	extra := map[string]string{}
	if home != "" {
		extra["CODEX_HOME"] = home
	}
	env := c.terminal.Host().ChildEnv(cfg, extra)
	if _, set := env["RUST_LOG"]; !set {
		env["RUST_LOG"] = "warn"
	}
	dir, _ := os.UserHomeDir()
	e := &errand{signed: make(chan appserver.LoginCompleted, 1)}
	if c.closing() {
		return nil, nil, errClosing
	}
	prog, err := appserver.Start(ctx, c.terminal.Host(), appserver.Launch{Command: command, Dir: dir, Env: env, Log: logPath(cfg), Config: cfg}, e,
		provider.Version())
	if err != nil {
		return nil, nil, err
	}
	// Track errand processes under mu so Close terminates any running errands on shutdown.
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		prog.Close()
		return nil, nil, errClosing
	}
	if c.errands == nil {
		c.errands = map[*appserver.Program]bool{}
	}
	c.errands[prog] = true
	c.mu.Unlock()
	go func() {
		defer transport.Recovered("forgetting an ended Codex errand")
		<-prog.Done()
		c.mu.Lock()
		delete(c.errands, prog)
		c.mu.Unlock()
	}()
	return prog, e, nil
}

// closing reports whether the Codex transport is shutting down.
func (c *Codex) closing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// Account describes the current Codex authentication state and rate limits.
type Account struct {
	// True when signed in or when Codex requires no OpenAI authentication.
	Signed bool
	Kind   string
	Email  string
	Plan   string
	// Latest ChatGPT plan rate-limit snapshot, or nil if unavailable.
	Limits *appserver.RateLimitSnapshot
}

// Said formats the account authentication method, plan, and email for display.
func (a Account) Said() string {
	var said string
	switch a.Kind {
	case "":
		return ""
	case appserver.AccountAPIKey:
		said = "an API key"
	case appserver.AccountChatGPT:
		said = strings.TrimSpace("ChatGPT " + a.Plan)
	case appserver.AccountBedrock:
		said = "Amazon Bedrock"
	case appserver.AccountGoogleGCP:
		said = "Google Cloud"
	default:
		said = a.Kind
	}
	if a.Email != "" {
		said += ", " + a.Email
	}
	return said
}

// Account queries Codex for its current sign-in state and rate limits.
func (c *Codex) Account(ctx context.Context, cfg *config.Config) (Account, error) {
	prog, _, err := c.errand(ctx, cfg)
	if err != nil {
		return Account{}, err
	}
	defer prog.Close()
	asking, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	var read appserver.AccountResponse
	if err := prog.Call(asking, appserver.MethodAccountRead, map[string]any{}, &read); err != nil {
		return Account{}, errandFailed(cfg, "read Codex account status", err)
	}
	account := Account{Signed: read.Account != nil || !read.RequiresOpenAIAuth}
	if read.Account != nil {
		account.Kind, account.Email, account.Plan = quoted(cfg, read.Account.Type), quoted(cfg, read.Account.Email), quoted(cfg, read.Account.PlanType)
	}
	if account.Kind == appserver.AccountChatGPT {
		var limits appserver.RateLimits
		if prog.Call(asking, appserver.MethodAccountRateLimits, map[string]any{}, &limits) == nil {
			account.Limits = &limits.RateLimits
		}
	}
	return account, nil
}

// Signing contains the login URL and optional device code for an interactive Codex sign-in flow.
type Signing struct {
	URL  string
	Code string
}

// signings tracks active interactive Codex login flows per profile.
type signings struct {
	mu   sync.Mutex
	held map[string]*signin
}

// signin stores the app server and login ID for an in-progress sign-in flow.
type signin struct {
	prog  *appserver.Program
	login string
}

// Grace period for canceling an in-progress login before closing its app server.
const loginStopWait = 5 * time.Second

// end cancels the pending login flow and terminates its app server.
func (s *signin) end() {
	if s.login != "" && s.prog.Alive() {
		asking, cancel := context.WithTimeout(context.Background(), loginStopWait)
		s.prog.Call(asking, appserver.MethodAccountLoginStop, appserver.LoginStopParams{LoginID: s.login}, nil)
		cancel()
	}
	s.prog.Close()
}

// endSigning cancels any pending sign-in flow for profile.
func (c *Codex) endSigning(profile string) {
	c.signing.mu.Lock()
	running := c.signing.held[profile]
	delete(c.signing.held, profile)
	c.signing.mu.Unlock()
	if running != nil {
		running.end()
	}
}

// SignIn starts a browser or device-code login flow for Codex, replacing any prior pending login for the profile.
func (c *Codex) SignIn(ctx context.Context, cfg *config.Config, device bool) (Signing, error) {
	command, err := c.program(ctx, cfg)
	if err != nil {
		return Signing{}, err
	}
	c.endSigning(cfg.Profile())
	prog, e, err := c.errandFrom(ctx, cfg, c.errandHome(cfg), command)
	if err != nil {
		return Signing{}, err
	}
	asking, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	kind := appserver.LoginChatGPT
	if device {
		kind = appserver.LoginDeviceCode
	}
	var started appserver.LoginResponse
	if err := prog.Call(asking, appserver.MethodAccountLogin, appserver.LoginParams{Type: kind}, &started); err != nil {
		prog.Close()
		return Signing{}, errandFailed(cfg, "start sign-in", err)
	}
	running := &signin{prog: prog, login: strings.TrimSpace(started.LoginID)}
	signing, err := signingOf(started, device)
	if err != nil {
		running.end()
		return Signing{}, err
	}
	c.signing.mu.Lock()
	if c.signing.held == nil {
		c.signing.held = map[string]*signin{}
	}
	before := c.signing.held[cfg.Profile()]
	c.signing.held[cfg.Profile()] = running
	c.signing.mu.Unlock()
	if before != nil {
		go func() {
			defer transport.Recovered("ending a replaced Codex sign-in")
			before.end()
		}()
	}
	go func() {
		defer transport.Recovered("waiting for a Codex sign-in to finish")
		wait := time.NewTimer(signingWait)
		defer wait.Stop()
		finished := false
		select {
		case <-e.signed:
			finished = true
		case <-wait.C:
		case <-prog.Done():
		case <-c.stop:
		}
		c.signing.mu.Lock()
		if c.signing.held[cfg.Profile()] == running {
			delete(c.signing.held, cfg.Profile())
		}
		c.signing.mu.Unlock()
		if finished {
			prog.Close()
			return
		}
		running.end()
	}()
	return signing, nil
}

// signingOf validates the login URL and device code returned by Codex.
func signingOf(started appserver.LoginResponse, device bool) (Signing, error) {
	signing := Signing{URL: strings.TrimSpace(cmp.Or(started.AuthURL, started.VerificationURL)), Code: strings.TrimSpace(started.UserCode)}
	address, err := url.Parse(signing.URL)
	switch {
	case err != nil, address.Scheme != "https" && address.Scheme != "http", address.Host == "", strings.ContainsFunc(signing.URL, unicode.IsSpace),
		strings.ContainsFunc(signing.URL, unicode.IsControl):
		return Signing{}, errors.New("Codex did not return a valid login URL, so sign-in was canceled. Update Codex with /programs update " +
			codexappconfig.Name + " and retry.")
	case device && signing.Code == "", len(signing.Code) > 64, strings.ContainsFunc(signing.Code, unicode.IsControl):
		return Signing{}, errors.New("Codex did not return a valid device code, so sign-in was canceled. Update Codex with /programs " +
			"update " + codexappconfig.Name + " and retry.")
	}
	return signing, nil
}

// SignOut cancels any pending sign-in flow and signs out Codex's own account for the profile.
func (c *Codex) SignOut(ctx context.Context, cfg *config.Config) error {
	c.endSigning(cfg.Profile())
	prog, _, err := c.errand(ctx, cfg)
	if err != nil {
		return err
	}
	defer prog.Close()
	asking, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	if err := prog.Call(asking, appserver.MethodAccountLogout, nil, nil); err != nil {
		return errandFailed(cfg, "sign out", err)
	}
	return nil
}

// Extras lists installed Codex plugins and Codex-managed MCP servers.
type Extras struct {
	Plugins []Plugin
	Servers []Server
}

type Plugin struct {
	Name, Marketplace string
	Enabled           bool
	// Availability string reported by Codex (empty on older Codex releases).
	Available string
}

// ID returns the marketplace-qualified plugin identifier.
func (p Plugin) ID() string {
	return p.Name + "@" + p.Marketplace
}

// Usable reports whether Codex marks the plugin as available.
func (p Plugin) Usable() bool {
	return p.Available == "" || strings.EqualFold(p.Available, "AVAILABLE")
}

// Default marketplace ID used when Codex omits the marketplace name.
const unnamedMarketplace = "openai-curated"

// listedPlugins normalizes installed plugins from plugin/list, deduplicating by ID and redacting availability text.
func listedPlugins(cfg *config.Config, list appserver.PluginList) []Plugin {
	var out []Plugin
	seen := map[string]bool{}
	for _, market := range list.Marketplaces {
		marketplace := cmp.Or(market.Name, unnamedMarketplace)
		for _, plugin := range market.Plugins {
			if !plugin.Installed || plugin.Name == "" {
				continue
			}
			found := Plugin{Name: plugin.Name, Marketplace: marketplace, Enabled: plugin.Enabled == nil || *plugin.Enabled,
				Available: quoted(cfg, strings.TrimSpace(plugin.Availability))}
			if seen[found.ID()] {
				continue
			}
			seen[found.ID()] = true
			out = append(out, found)
		}
	}
	return out
}

type Server struct {
	Name string
	// Exposed tool count, authentication status, runtime status, and startup error message.
	Tools       int
	Auth, State string
	Failure     string
}

// Extras queries Codex for installed plugins and Codex-managed MCP servers, returning partial results alongside joined errors.
func (c *Codex) Extras(ctx context.Context, cfg *config.Config) (Extras, error) {
	prog, _, err := c.errand(ctx, cfg)
	if err != nil {
		return Extras{}, err
	}
	defer prog.Close()
	asking, cancel := context.WithTimeout(ctx, 2*askWait)
	defer cancel()
	var extras Extras
	var problems []error
	var plugins appserver.PluginList
	if err := prog.Call(asking, appserver.MethodPluginList, map[string]any{}, &plugins); err != nil {
		problems = append(problems, errandFailed(cfg, "list plugins", err))
	}
	extras.Plugins = listedPlugins(cfg, plugins)
	cursor := ""
	for range 20 {
		var servers appserver.MCPServerList
		if err := prog.Call(asking, appserver.MethodMCPServerStatus, appserver.ListParams{Cursor: cursor}, &servers); err != nil {
			problems = append(problems, errandFailed(cfg, "list MCP servers", err))
			break
		}
		for _, server := range servers.Data {
			extras.Servers = append(extras.Servers, Server{Name: server.Name, Tools: len(server.Tools), Auth: quoted(cfg, server.Auth),
				State: quoted(cfg, server.Runtime), Failure: quoted(cfg, server.Failure)})
		}
		if servers.NextCursor == nil || *servers.NextCursor == "" {
			break
		}
		cursor = *servers.NextCursor
	}
	return extras, errors.Join(problems...)
}

// Threads returns bound Codex thread metadata keyed by session ID for the profile.
func (c *Codex) Threads(ctx context.Context, cfg *config.Config) (map[string]Bound, error) {
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return nil, err
	}
	listed, _, err := sessions.ListBare(ctx, store, &sessionsv1.Filter{Profile: cfg.Profile(), IncludeArchived: true, IncludeHidden: true,
		IncludeChildren: true, IncludeEmpty: true, IncludeOwned: true, IncludePinned: true})
	if err != nil {
		return nil, err
	}
	out := map[string]Bound{}
	for _, session := range listed {
		if thread := boundOf(session); thread.ID != "" {
			out[session.GetId()] = thread
		}
	}
	return out, nil
}

// Stop terminates all live Codex app servers for the profile and waits for them to exit.
func (c *Codex) Stop(ctx context.Context, cfg *config.Config) (int, error) {
	var running []*appserver.Program
	for _, t := range c.threadsOf(cfg.Profile()) {
		if prog := t.retire(""); prog != nil {
			running = append(running, prog)
		}
	}
	gone := time.NewTimer(goneWait)
	defer gone.Stop()
	for _, prog := range running {
		select {
		case <-prog.Done():
		case <-gone.C:
			return len(running), fmt.Errorf("Codex app server did not exit within %s of shutdown.", goneWait)
		case <-ctx.Done():
			return len(running), ctx.Err()
		}
	}
	return len(running), nil
}

// Forget removes the given Codex threads for the profile's sessions from their Codex directories
// and clears them from saved sessions. Older Codex releases fall back to archiving and deleting the archive file.
func (c *Codex) Forget(ctx context.Context, cfg *config.Config, threads map[string]Bound) (int, error) {
	if len(threads) == 0 {
		return 0, nil
	}
	var ending []*appserver.Program
	for _, t := range c.threadsOf(cfg.Profile()) {
		if _, going := threads[t.session]; going {
			if prog := t.retire(""); prog != nil {
				ending = append(ending, prog)
			}
		}
	}
	// Wait for running app servers to exit so they do not rewrite deleted thread files.
	ended := time.NewTimer(goneWait)
	defer ended.Stop()
	for _, prog := range ending {
		select {
		case <-prog.Done():
		case <-ended.C:
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	byFolder := map[string]map[string]Bound{}
	for session, thread := range threads {
		home := cmp.Or(thread.Folder, c.folder(cfg))
		if byFolder[home] == nil {
			byFolder[home] = map[string]Bound{}
		}
		byFolder[home][session] = thread
	}
	gone := 0
	var problems []error
	for home, held := range byFolder {
		prog, _, err := c.errandIn(ctx, cfg, home)
		if err != nil {
			problems = append(problems, fmt.Errorf("Failed to delete Codex threads in %s because Codex did not start: %v", home, err))
			continue
		}
		for session, thread := range held {
			if err := forgetThread(ctx, prog, home, thread.ID); err != nil {
				problems = append(problems, fmt.Errorf("Failed to delete Codex thread for session %s: %v", session,
					errandFailed(cfg, "delete thread", err)))
				continue
			}
			gone++
			c.keep(ctx, cfg, session, Bound{})
		}
		prog.Close()
	}
	return gone, errors.Join(problems...)
}

// forgetThread deletes a thread via thread/delete, falling back to archiving and removing the archive file on older Codex releases.
func forgetThread(ctx context.Context, prog *appserver.Program, home, id string) error {
	asking, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	err := prog.Call(asking, appserver.MethodThreadDelete, appserver.ThreadNamed{ThreadID: id}, nil)
	if err == nil {
		return nil
	}
	// Older Codex releases without thread/delete return method-not-found or invalid-request.
	if refused, ok := errors.AsType[*acp.Error](err); !ok || refused.Code != appserver.CodeMethodNotFound && refused.Code != appserver.CodeInvalidRequest {
		return err
	}
	if err := prog.Call(asking, appserver.MethodThreadArchive, appserver.ThreadNamed{ThreadID: id}, nil); err != nil {
		return err
	}
	// Validate thread ID format before scanning archived_sessions filenames.
	if !threadID().MatchString(id) {
		return fmt.Errorf("Codex archived the thread, but ID %q is not a safe identifier, so the archive file was retained.", id)
	}
	folder := filepath.Join(home, "archived_sessions")
	entries, err := os.ReadDir(folder)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var problems []error
	for _, entry := range entries {
		if entry.IsDir() || !strings.Contains(entry.Name(), id) {
			continue
		}
		if err := os.Remove(filepath.Join(folder, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}

// Valid Codex thread ID pattern safe for substring filename matching, compiled on first use.
var threadID = lazyRegexp(`^[A-Za-z0-9][A-Za-z0-9_-]{7,}$`)
