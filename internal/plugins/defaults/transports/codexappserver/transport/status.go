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
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// How long a sign-in of Codex's own may wait for the user to finish it
const signingWait = 10 * time.Minute

// How the Codex app stands for a profile, as the screens, the doctor and the report of the install say it
type Standing struct {
	// The program and its release, read when asked to look, and why it can't run, empty when it can
	Program string
	Version string
	Problem string
	// The program is the one the package manager installed
	Managed bool
	// Providers of the profile whose request format is the Codex app, by their names
	Providers []string
	// Folder Codex keeps its threads and settings in, and whose sign-in it uses
	Folder string
	SignIn string
	// App servers running for the sessions of the profile
	Live []Live
}

// One app server running for a session
type Live struct {
	Session string
	Thread  string
	Model   string
	PID     int
	// It works on a turn now, or waits on tools of icebath's
	Working bool
	// Last time it served a request
	Served time.Time
	// Times Codex shortened its thread here, the tokens its last request held and the model's window
	Compactions int
	Tokens      int64
	Window      int64
}

// How the Codex app stands for the profile of the settings. Look reads the program and its release, which runs it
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

// App servers running for sessions of every profile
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

// Names of the providers of the profile whose request format is the Codex app
func (c *Codex) Providers(cfg *config.Config) []string {
	var names []string
	for _, instance := range c.providers.Instances(cfg) {
		if instance.Spec.Mode == provider.ModeCodexAppServer {
			names = append(names, instance.ID)
		}
	}
	return names
}

// Folder Codex keeps its threads, settings and sign-in in for the profile
func (c *Codex) Folder(cfg *config.Config) string {
	return c.folder(cfg)
}

// Log the app servers of the profile write what they say on their standard error to
func Log(cfg *config.Config) string {
	return logPath(cfg)
}

// Why Codex can't reach the provider of the route as the profile's Sign-in says it signs in, nil when it can
func (c *Codex) Reachable(cfg *config.Config, route provider.Route) error {
	_, err := c.reaching(cfg, route)
	return err
}

// Request formats of providers Codex can't reach, by the words a user knows each by, as Codex reaches models over the OpenAI responses
// API alone
var unreachable = map[provider.APIMode]string{provider.ModeAnthropicMessages: "Anthropic messages", provider.ModeBedrockConverse: "Bedrock Converse",
	provider.ModeGeminiNative: "Gemini generateContent", provider.ModeACP: "the Agent Client Protocol"}

// The words of a request format Codex can't reach a provider by, false for one it can
func Unreachable(mode provider.APIMode) (string, bool) {
	format, refused := unreachable[mode]
	return format, refused
}

// Key of the request format of a provider of a profile
func modeKey(name string) string {
	return providerconfig.Key + "." + name + "." + providerconfig.APIMode
}

// Has the provider of the profile run on the Codex app, or on the request format of its kind again, answering whether anything changed:
// nothing is written when it already runs as asked. With a session, for that session alone: the session keeps a choice of its own only
// while it differs from what the session runs with otherwise, an empty format standing for the kind's own
func (c *Codex) Use(ctx context.Context, cfg *config.Config, name, session string, on bool) (bool, error) {
	instance, ok := c.providers.Instance(cfg, name)
	if !ok {
		return false, fmt.Errorf("The profile has no provider named %s. Its providers are in /providers.", name)
	}
	key := modeKey(instance.ID)
	if session == "" {
		// The profile's own settings, without the layer of the session the switch may come from
		profile := cfg.In(cfg.Profile())
		held, ok := c.providers.Instance(profile, instance.ID)
		if !ok {
			return false, fmt.Errorf("%s is set up for this session alone, not in the profile, so it can be switched for this session only.",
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
	// What the session runs with but for a choice of its own: its profile's, or what it took from the profile when it first ran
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

// A session of the profile as its Codex thread would start: the settings it runs with, its profile's with its own over them, the folder
// it works in, and whether it is offered a tool that runs commands, without which Codex only reads and asks before each command
type Session struct {
	Config   *config.Config
	Folder   string
	Commands bool
}

// How the session of the profile would start a Codex thread, read from its record: the tools it is offered as the tools host offers them
// on its place, its folder handed to the tools only where it is there, so no worktree is made again for a look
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
	env := &tools.Env{Config: seated.Config, Platform: cmp.Or(sessions.Surface(record), "tui")}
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

// The record of a session of the profile, one of another profile refused as one there is none of
func owned(ctx context.Context, cfg *config.Config, store sessions.Store, session string) (*sessionsv1.Session, error) {
	record, err := store.Get(ctx, session)
	if err == nil && record.GetProfile() != cfg.Profile() {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Sprintf("There is no session %s on the %s profile. Your sessions are in /sessions.",
			session, cfg.Profile()))
	}
	return record, err
}

// Installs Codex with the package manager, or updates it to the version pinned, answering where its program is
func (c *Codex) Install(ctx context.Context, cfg *config.Config) (string, error) {
	return c.packages.Host().Provide(ctx, cfg, codexappconfig.Name)
}

// What a short-lived app server hears: the end of a sign-in it runs. Every ask of it is refused, as it runs no turn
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

// errand starts an app server for a profile task, such as reading Codex's sign-in status. The server uses Codex's own sign-in and folder,
// does not receive a key, and writes its standard error to the profile's log.
func (c *Codex) errand(ctx context.Context, cfg *config.Config) (*appserver.Program, *errand, error) {
	return c.errandIn(ctx, cfg, c.errandHome(cfg))
}

// Folder of Codex an errand of the profile runs on: the one its settings name, made when it is missing as Codex does not start on a folder
// CODEX_HOME names that is not there, otherwise none, so the program finds its own as a thread's program does
func (c *Codex) errandHome(cfg *config.Config) string {
	if strings.TrimSpace(cfg.GetString(codexappconfig.Folder)) != "" {
		home := c.folder(cfg)
		os.MkdirAll(home, 0o700)
		return home
	}
	return ""
}

// An app server for an errand of the profile on the threads and sign-in of the folder of Codex named, the one Codex finds itself when empty.
// A read or a removal never installs Codex: one it is missing for says so
func (c *Codex) errandIn(ctx context.Context, cfg *config.Config, home string) (*appserver.Program, *errand, error) {
	command, err := c.find(ctx, cfg, false)
	if err != nil {
		return nil, nil, err
	}
	return c.errandFrom(ctx, cfg, home, command)
}

// An app server for an errand of the profile on the folder of Codex named, started from the program given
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
	// No app server outlives icebath: one started as icebath went ends at once, any other is ended by Close while it runs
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
		<-prog.Done()
		c.mu.Lock()
		delete(c.errands, prog)
		c.mu.Unlock()
	}()
	return prog, e, nil
}

// Whether icebath is on its way out, so no app server starts
func (c *Codex) closing() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// The account Codex's own sign-in signs in, as Codex says it
type Account struct {
	// Signed in, and with what: a ChatGPT plan with its email, or an API key
	Signed bool
	Kind   string
	Email  string
	Plan   string
	// The limits of a ChatGPT plan as Codex read them, nil when it read none
	Limits *appserver.RateLimitSnapshot
}

// The account in words: a ChatGPT plan, an API key or another kind of account Codex names, with its email. Empty when signed in with no
// account, as the model provider Codex's own settings name takes no OpenAI sign-in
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

// What Codex's own sign-in is for the profile, read from a short-lived app server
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
		return Account{}, errandFailed(cfg, "say whose sign-in it holds", err)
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

// A sign-in of Codex's own the user makes: where they sign in, or the code they type there, which ends in the background
type Signing struct {
	URL  string
	Code string
}

// Sign-ins of Codex's own running, by profile, so a new one or a sign-out ends the one before
type signings struct {
	mu   sync.Mutex
	held map[string]*signin
}

// A sign-in that waits on the user: the app server that runs it and the id Codex gave it
type signin struct {
	prog  *appserver.Program
	login string
}

// How long Codex is given to stop a sign-in that has not finished before its app server ends
const loginStopWait = 5 * time.Second

// Ends a sign-in that has not finished: Codex is asked to stop it, which closes the page a browser sign-in is served at, then its app server
// ends
func (s *signin) end() {
	if s.login != "" && s.prog.Alive() {
		asking, cancel := context.WithTimeout(context.Background(), loginStopWait)
		s.prog.Call(asking, appserver.MethodAccountLoginStop, appserver.LoginStopParams{LoginID: s.login}, nil)
		cancel()
	}
	s.prog.Close()
}

// Ends the sign-in of the profile that still waits on the user, when one does
func (c *Codex) endSigning(profile string) {
	c.signing.mu.Lock()
	running := c.signing.held[profile]
	delete(c.signing.held, profile)
	c.signing.mu.Unlock()
	if running != nil {
		running.end()
	}
}

// Starts a sign-in of Codex's own for the profile, in a browser on this computer or by a code typed on another device, Codex installed for it
// when the settings allow. A sign-in of the profile before it ends first, as a browser sign-in holds the address its page is served at. The
// app server that runs it stays until the user finished or the wait ran out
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
		return Signing{}, errandFailed(cfg, "start the sign-in", err)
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
		go before.end()
	}
	go func() {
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

// Where the user signs in and the code they type there, as Codex gave them: a web address, and a short code of plain characters that a sign-in
// by code can't be without. Anything else is no sign-in a user can finish
func signingOf(started appserver.LoginResponse, device bool) (Signing, error) {
	signing := Signing{URL: strings.TrimSpace(cmp.Or(started.AuthURL, started.VerificationURL)), Code: strings.TrimSpace(started.UserCode)}
	address, err := url.Parse(signing.URL)
	switch {
	case err != nil, address.Scheme != "https" && address.Scheme != "http", address.Host == "", strings.ContainsFunc(signing.URL, unicode.IsSpace),
		strings.ContainsFunc(signing.URL, unicode.IsControl):
		return Signing{}, errors.New("Codex gave no web address to sign in at, so the sign-in was stopped. Update Codex in /programs and try again.")
	case device && signing.Code == "", len(signing.Code) > 64, strings.ContainsFunc(signing.Code, unicode.IsControl):
		return Signing{}, errors.New("Codex gave no code to type at its sign-in page, so the sign-in was stopped. Update Codex in /programs and try again.")
	}
	return signing, nil
}

// Signs Codex's own sign-in out for the profile. A sign-in still waiting on the user ends first, so it can't sign Codex in again after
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

// What Codex brings of its own beside icebath's tools: its plugins and its MCP servers
type Extras struct {
	Plugins []Plugin
	Servers []Server
}

type Plugin struct {
	Name, Marketplace string
	Enabled           bool
	// Whether Codex says it can be used, as Codex wrote it, empty from a release that says nothing of it
	Available string
}

// Id Codex knows the plugin by
func (p Plugin) ID() string {
	return p.Name + "@" + p.Marketplace
}

// Whether Codex says the plugin can be used: AVAILABLE in any case, or nothing, from a release that says nothing of it
func (p Plugin) Usable() bool {
	return p.Available == "" || strings.EqualFold(p.Available, "AVAILABLE")
}

// Marketplace Codex names its own, which a plugin of a marketplace listed with no name is of
const unnamedMarketplace = "openai-curated"

// The plugins installed as plugin/list lists them, the first listed of an id kept, what Codex says of whether each can be used masked for
// the profile, as the screens show it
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
	// Tools it offers, how its sign-in stands, how it runs and why it failed, as Codex says them
	Tools       int
	Auth, State string
	Failure     string
}

// Codex's own plugins and MCP servers for the profile, read from a short-lived app server. What could not be read is said in the error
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
		problems = append(problems, errandFailed(cfg, "list its plugins", err))
	}
	extras.Plugins = listedPlugins(cfg, plugins)
	cursor := ""
	for range 20 {
		var servers appserver.MCPServerList
		if err := prog.Call(asking, appserver.MethodMCPServerStatus, appserver.ListParams{Cursor: cursor}, &servers); err != nil {
			problems = append(problems, errandFailed(cfg, "list its MCP servers", err))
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

// The Codex threads the sessions of the profile are bound to, by session, each with the folder Codex keeps it in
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

// Ends the app servers running for the sessions of the profile and waits until each ended, answering how many ran. An error when one still
// ran past the wait, or ctx ended first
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
			return len(running), fmt.Errorf("An app server of the Codex app still ran %s after it was ended.", goneWait)
		case <-ctx.Done():
			return len(running), ctx.Err()
		}
	}
	return len(running), nil
}

// Forget removes the given Codex threads for the profile's sessions from their Codex folders, using a separate app server for each
// folder, and clears them from the saved sessions. A Codex release that does not delete threads archives them, and the archive file
// is then deleted. It returns the number removed, and the error lists the threads that could not be removed.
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
	// A thread is removed once the app server that had it open ended, so nothing writes it again after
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
			problems = append(problems, fmt.Errorf("The Codex threads in %s were left, as Codex did not start: %v", home, err))
			continue
		}
		for session, thread := range held {
			if err := forgetThread(ctx, prog, home, thread.ID); err != nil {
				problems = append(problems, fmt.Errorf("The Codex thread of the session %s was left: %v", session,
					errandFailed(cfg, "remove it", err)))
				continue
			}
			gone++
			c.keep(ctx, cfg, session, Bound{})
		}
		prog.Close()
	}
	return gone, errors.Join(problems...)
}

// Deletes the thread, or for a release that deletes none, archives it and removes the file Codex archived it to
func forgetThread(ctx context.Context, prog *appserver.Program, home, id string) error {
	asking, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	err := prog.Call(asking, appserver.MethodThreadDelete, appserver.ThreadNamed{ThreadID: id}, nil)
	if err == nil {
		return nil
	}
	// A release before thread/delete refuses it as a request it does not know
	if refused, ok := errors.AsType[*acp.Error](err); !ok || refused.Code != appserver.CodeMethodNotFound && refused.Code != appserver.CodeInvalidRequest {
		return err
	}
	if err := prog.Call(asking, appserver.MethodThreadArchive, appserver.ThreadNamed{ThreadID: id}, nil); err != nil {
		return err
	}
	// The id is Codex's, so it names a file of the archive only as a plain word of it, never a pattern or a path of its own
	if !threadID.MatchString(id) {
		return fmt.Errorf("Codex archived the thread, but its id %q is no plain name, so its archived file was left.", id)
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

// What a thread id of Codex is made of
var threadID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{7,}$`)
