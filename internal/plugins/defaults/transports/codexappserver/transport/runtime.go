package transport

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Version cache TTL and timeout for short app server RPC calls.
const (
	versionKept = 10 * time.Minute
	askWait     = 30 * time.Second
)

// Codex model_providers key synthesized when routing through an icebath-managed API key or base URL.
const ownProvider = "icebath"

// Bound records the Codex thread ID, Codex directory, and tool hash persisted on a session.
type Bound struct {
	ID     string `json:"id"`
	Folder string `json:"folder"`
	Tools  string `json:"tools"`
}

// waiting pairs an active dynamic tool call with the channel receiving its result.
type waiting struct {
	call   *sessionsv1.ToolCall
	answer chan appserver.ToolCallAnswer
}

// incoming represents an app server notification or dynamic tool call queued for the active turn loop.
type incoming struct {
	method string
	params json.RawMessage
	call   *waiting
}

// inbox is a non-blocking FIFO queue delivering app server events to the turn driver.
type inbox struct {
	mu    sync.Mutex
	items []incoming
	ready chan struct{}
}

func newInbox() *inbox {
	return &inbox{ready: make(chan struct{}, 1)}
}

func (b *inbox) put(item incoming) {
	b.mu.Lock()
	b.items = append(b.items, item)
	b.mu.Unlock()
	select {
	case b.ready <- struct{}{}:
	default:
	}
}

// take pops the oldest queued item, returning false if the inbox is empty.
func (b *inbox) take() (incoming, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.items) == 0 {
		return incoming{}, false
	}
	item := b.items[0]
	b.items = b.items[1:]
	if len(b.items) > 0 {
		select {
		case b.ready <- struct{}{}:
		default:
		}
	}
	return item, true
}

// thread manages the Codex app server process, thread state, and active turn for a session.
type thread struct {
	c       *Codex
	profile string
	session string
	// Serializes turns on this session.
	running sync.Mutex

	mu   sync.Mutex
	prog *appserver.Program
	// Process generation counter, incremented each time a new app server process starts so stale events are ignored.
	gen int
	// Launch key and parsed Codex binary version.
	launch  string
	version appserver.Version
	// Hash of the last ChatGPT token pushed to this app server process.
	signed string
	// Route and config from the latest request, used for token renewal and mid-turn requests.
	route provider.Route
	cfg   *config.Config
	// Session host providing approval and prompt callbacks.
	host *provider.Session
	// The active Codex thread ID, load status, config hash, and model name.
	id     string
	loaded bool
	shape  string
	model  string
	// Maps exposed Codex tool names back to icebath tool names, and Codex MCP server names back to icebath server names.
	names  map[string]string
	handed map[string]string
	// Cached plugin availability keyed by plugin ID for pluginsGen.
	plugins    map[string]bool
	pluginsGen int
	// Server generation and per-server config hashes already checked via mcpServerStatus/list.
	serversGen    int
	serversLooked map[string]string
	// Delegated MCP servers reclaimed by icebath after Codex failed or refused to start them.
	reclaimed map[string]reclaim
	// Last activity timestamp and whether a turn is currently streaming.
	used      time.Time
	streaming bool
	// Active turn ID, start time, and event queue.
	turn   string
	opened time.Time
	inbox  *inbox
	// Pending dynamic tool calls in arrival order.
	waits []*waiting
	// Active server-initiated RPC requests keyed by JSON-RPC request ID.
	asking map[string]context.CancelFunc
	// Cumulative token totals, last input token count, model window size, and unbilled turn delta.
	total     appserver.Tokens
	totals    bool
	lastInput int64
	window    int64
	spent     appserver.Tokens
	// Latest rate-limit snapshot and notification tracking.
	limits     *appserver.RateLimitSnapshot
	limitsAt   time.Time
	limitsTold bool
	// Latest service tier sent to the thread.
	tier  string
	tiers bool
	// Number of automatic or manual thread compactions in this process.
	compactions int
	// Pending file change previews keyed by item ID.
	changes map[string][]appserver.Change
	// Deduplication set for app server warnings already displayed.
	warned map[string]bool
	// Session task list revision the last Codex plan in this thread was given.
	planned int
}

// idleEnd returns the idle expiration deadline and whether an app server is currently running.
func (t *thread) idleEnd(idle time.Duration) (time.Time, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.prog == nil {
		return time.Time{}, false
	}
	if idle <= 0 || t.streaming || t.used.IsZero() {
		return time.Time{}, true
	}
	// Extends the idle deadline 4x while waiting on external icebath tool calls.
	if t.turn != "" {
		if idle > math.MaxInt64/4 {
			return time.Time{}, true
		}
		idle *= 4
	}
	return t.used.Add(idle), true
}

// retire shuts down the session's app server, aborts pending tool waits, and returns any running Program that was stopped.
func (t *thread) retire(why string) *appserver.Program {
	t.mu.Lock()
	prog := t.prog
	t.prog, t.loaded, t.turn, t.signed = nil, false, "", ""
	t.gen++
	waits := t.waits
	t.waits = nil
	for _, cancel := range t.asking {
		cancel()
	}
	t.asking = map[string]context.CancelFunc{}
	t.mu.Unlock()
	for _, w := range waits {
		close(w.answer)
	}
	if prog == nil {
		return nil
	}
	if why != "" {
		log.Info().Str("session", t.session).Msg(why)
	}
	closeAside(prog)
	return prog
}

// program resolves the Codex binary path, auto-installing it when configured.
func (c *Codex) program(ctx context.Context, cfg *config.Config) (string, error) {
	return c.find(ctx, cfg, cfg.GetBool(codexappconfig.Install))
}

// find locates the configured Codex binary or resolves the managed package binary, optionally installing it.
func (c *Codex) find(ctx context.Context, cfg *config.Config, install bool) (string, error) {
	env := c.terminal.Host().ChildEnv(cfg, nil)
	path := ""
	if key, ok := terminal.PathKey(env); ok {
		path = env[key]
	}
	if named := strings.TrimSpace(cfg.GetString(codexappconfig.Program)); named != "" {
		if found := packages.Which(named, path); found != "" {
			return found, nil
		}
		return "", fmt.Errorf("Configured Codex program %s was not found. Change it with /settings codex_app.program, or "+
			"leave it blank to use the managed installation.", named)
	}
	if found := c.packages.Host().Program(ctx, cfg, codexappconfig.Name, codexappconfig.Name, install); found != "" {
		return found, nil
	}
	switch {
	case install:
		return "", errors.New("Codex is missing and could not be installed. Run /codex install, then retry.")
	case cfg.GetBool(codexappconfig.Install):
		return "", errors.New("Codex is not installed yet. It installs automatically on first session use, or you can run /codex install now.")
	}
	return "", errors.New("Codex is not installed. Run /codex install, or turn on /settings codex_app.install.")
}

// release checks the Codex binary version, caching results per file stamp unless recently modified.
func (c *Codex) release(ctx context.Context, cfg *config.Config, command string) (appserver.Version, error) {
	if _, err := os.Stat(command); err != nil {
		return appserver.Version{}, fmt.Errorf("Cannot read program %s: %v.", command, err)
	}
	stamp, settled := fsx.Settled(command)
	c.mu.Lock()
	seen, ok := c.versions[command]
	c.mu.Unlock()
	if !ok || !settled || seen.stamp != stamp || time.Since(seen.at) > versionKept {
		v, err := appserver.Check(ctx, command, c.terminal.Host().ChildEnv(cfg, nil))
		seen = checked{version: v, failure: err, at: time.Now(), stamp: stamp}
		if settled {
			c.mu.Lock()
			c.versions[command] = seen
			c.mu.Unlock()
		}
	}
	if seen.failure != nil {
		return appserver.Version{}, seen.failure
	}
	if seen.version.Before(appserver.Least) {
		return seen.version, fmt.Errorf("Codex %s is older than the minimum supported version %s. Update it with /programs update %s or "+
			"with your package manager.", seen.version, appserver.Least, codexappconfig.Name)
	}
	return seen.version, nil
}

// folder returns the configured Codex directory, falling back to CODEX_HOME or ~/.codex.
func (c *Codex) folder(cfg *config.Config) string {
	if named := strings.TrimSpace(cfg.GetString(codexappconfig.Folder)); named != "" {
		return named
	}
	if named := strings.TrimSpace(cfg.Getenv("CODEX_HOME")); named != "" {
		return named
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".codex"
	}
	return filepath.Join(home, ".codex")
}

// logPath returns the Codex app server stderr log path for the active profile.
func logPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", codexappconfig.LogName)
}

// chatGPTAccount extracts the chatgpt_account_id claim from a JWT access token.
func chatGPTAccount(token string) string {
	auth, _ := credentials.Claims(token)["https://api.openai.com/auth"].(map[string]any)
	id, _ := auth["chatgpt_account_id"].(string)
	return strings.TrimSpace(id)
}

// chatGPTPlan extracts the chatgpt_plan_type claim from a JWT access token, or nil if absent.
func chatGPTPlan(token string) *string {
	auth, _ := credentials.Claims(token)["https://api.openai.com/auth"].(map[string]any)
	if plan, _ := auth["chatgpt_plan_type"].(string); strings.TrimSpace(plan) != "" {
		return &plan
	}
	return nil
}

// fingerprint returns a short SHA-256 prefix for comparing secret values without storing them.
func fingerprint(secret string) string {
	if secret == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:8])
}

// reach describes how Codex authenticates and connects to a provider route.
type reach struct {
	// Use Codex's built-in sign-in without passing icebath credentials.
	own bool
	// ChatGPT OAuth token and account ID.
	token, account string
	// The synthesized Codex model provider name and thread configuration overrides.
	provider string
	config   map[string]any
}

// reaching validates route compatibility and builds the Codex connection settings.
func (c *Codex) reaching(cfg *config.Config, route provider.Route) (reach, error) {
	if cfg.GetString(codexappconfig.SignIn) == codexappconfig.ByCodex {
		return reach{own: true}, nil
	}
	if route.Sign != nil {
		return reach{}, fmt.Errorf("%s uses custom request signing (such as AWS SigV4), which Codex does not support. Choose another "+
			"API mode in /providers.", route.Provider)
	}
	claim := c.providers.Claim(route.BaseURL)
	var native provider.APIMode
	if claim.Claimed {
		native = claim.Mode
	} else if spec, ok := c.providers.RouteSpec(route); ok {
		native = spec.Mode
	}
	if format, refused := Unreachable(native); refused {
		return reach{}, fmt.Errorf("Codex only supports the OpenAI Responses API, while %s uses %s. "+
			"Choose another API mode in /providers, or set /settings codex_app.signin to Codex account.", route.Provider, format)
	}
	if account := chatGPTAccount(route.APIKey); account != "" {
		r := reach{token: route.APIKey, account: account}
		if base := strings.TrimRight(route.BaseURL, "/"); base != "" && !c.providers.Claim(base).SignIn {
			r.config = map[string]any{"chatgpt_base_url": strings.TrimSuffix(base, "/codex") + "/"}
		}
		return r, nil
	}
	if strings.TrimSpace(route.BaseURL) == "" {
		return reach{}, fmt.Errorf("%s is missing a Base URL for Codex. Set it with /providers address %s <address>.", route.Provider,
			route.Provider)
	}
	made := map[string]any{"name": cmp.Or(route.Provider, ownProvider), "base_url": strings.TrimRight(route.BaseURL, "/"), "wire_api": "responses"}
	if len(route.Headers) > 0 {
		headers := map[string]any{}
		for name, value := range route.Headers {
			headers[name] = value
		}
		made["http_headers"] = headers
	}
	// Pass the API key over the private app-server RPC pipe instead of child process environment variables.
	if key := strings.TrimSpace(route.APIKey); key != "" {
		made["experimental_bearer_token"] = key
	}
	return reach{provider: ownProvider, config: map[string]any{"model_providers." + ownProvider: made}}, nil
}

// ready ensures the session's Codex app server is running with current launch settings and authentication.
func (t *thread) ready(ctx context.Context, cfg *config.Config, route provider.Route, folder string, how reach) (*appserver.Program, error) {
	c := t.c
	command, err := c.program(ctx, cfg)
	if err != nil {
		return nil, own(route, provider.ErrInvalidRequest, err.Error())
	}
	version, err := c.release(ctx, cfg, command)
	if err != nil {
		return nil, own(route, provider.ErrInvalidRequest, err.Error())
	}
	home := c.folder(cfg)
	launch := strings.Join([]string{command, home, fmt.Sprint(how.own)}, "\x00")
	t.mu.Lock()
	prog := t.prog
	if prog != nil && (!prog.Alive() || t.launch != launch) {
		t.mu.Unlock()
		t.retire("Restarting session Codex app server because launch settings changed.")
		t.mu.Lock()
		prog = nil
	}
	t.mu.Unlock()
	if prog == nil {
		extra := map[string]string{}
		if strings.TrimSpace(cfg.GetString(codexappconfig.Folder)) != "" {
			extra["CODEX_HOME"] = c.errandHome(cfg)
		}
		env := c.terminal.Host().ChildEnv(cfg, extra)
		if _, set := env["RUST_LOG"]; !set {
			env["RUST_LOG"] = "warn"
		}
		dir := folder
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			dir, _ = os.UserHomeDir()
		}
		t.mu.Lock()
		t.gen++
		gen := t.gen
		t.mu.Unlock()
		started, err := appserver.Start(ctx, c.terminal.Host(), appserver.Launch{Command: command, Dir: dir, Env: env, Log: logPath(cfg), Config: cfg},
			listener{t: t, gen: gen}, provider.Version())
		if err != nil {
			if failure := fromCrash(route, route.Model, err); failure != nil {
				return nil, failure
			}
			return nil, own(route, provider.ErrServer, err.Error())
		}
		if v, ok := appserver.ParseVersion(started.Hello.UserAgent); ok {
			version = v
		}
		t.mu.Lock()
		t.prog, t.launch, t.version, t.loaded, t.signed, t.totals = started, launch, version, false, "", false
		t.inbox = newInbox()
		t.mu.Unlock()
		prog = started
		go t.watch(started, gen)
	}
	if err := t.signIn(ctx, prog, route, how); err != nil {
		return nil, err
	}
	return prog, nil
}

// watch emits an unexpected-exit monitoring event if the app server terminates before retirement.
func (t *thread) watch(prog *appserver.Program, gen int) {
	defer transport.Recovered("handling a Codex app server's exit")
	<-prog.Done()
	t.mu.Lock()
	unexpected := t.gen == gen
	t.mu.Unlock()
	if !unexpected {
		return
	}
	said := prog.Tail(3)
	log.Warn().Str("session", t.session).Str("said", said).Msg("Codex app server exited unexpectedly")
	t.c.told(Event{Kind: Exited, Profile: t.profile, Failure: said})
	t.retire("")
}

// signIn authenticates the app server using either a route ChatGPT token or Codex's own stored credentials.
func (t *thread) signIn(ctx context.Context, prog *appserver.Program, route provider.Route, how reach) error {
	switch {
	case how.token != "":
		mark := fingerprint(how.token)
		t.mu.Lock()
		done := t.signed == mark
		t.mu.Unlock()
		if done {
			return nil
		}
		asking, cancel := context.WithTimeout(ctx, askWait)
		defer cancel()
		var answered appserver.LoginResponse
		err := prog.Call(asking, appserver.MethodAccountLogin, appserver.LoginParams{Type: appserver.LoginTokens, AccessToken: how.token,
			AccountID: how.account, PlanType: chatGPTPlan(how.token)}, &answered)
		if err != nil {
			if failure := fromCrash(route, route.Model, err); failure != nil {
				return failure
			}
			return own(route, provider.ErrAuth, "Codex rejected the "+route.Provider+" ChatGPT token: "+strs.Full(err.Error()))
		}
		t.mu.Lock()
		t.signed = mark
		t.mu.Unlock()
	case how.own:
		t.mu.Lock()
		done := t.signed == "own"
		t.mu.Unlock()
		if done {
			return nil
		}
		asking, cancel := context.WithTimeout(ctx, askWait)
		defer cancel()
		var account appserver.AccountResponse
		if err := prog.Call(asking, appserver.MethodAccountRead, map[string]any{}, &account); err != nil {
			if failure := fromCrash(route, route.Model, err); failure != nil {
				return failure
			}
			return own(route, provider.ErrServer, "Failed to read Codex account status: "+strs.Full(err.Error()))
		}
		if account.Account == nil && account.RequiresOpenAIAuth {
			return own(route, provider.ErrAuth, "Codex is not signed in. Run /codex signin, or set /settings codex_app.signin to Provider account for "+
				route.Provider+".")
		}
		t.mu.Lock()
		t.signed = "own"
		t.mu.Unlock()
	}
	return nil
}

// own constructs a user-facing provider.APIError generated locally by icebath.
func own(route provider.Route, kind provider.ErrorKind, message string) *provider.APIError {
	return &provider.APIError{Provider: route.Provider, Model: route.Model, Kind: kind, Message: message, Own: true}
}

// fromCrash returns the request error for err when the app server call failed because icebath's own code handling its messages
// panicked, which is not retried, or nil for any other failure.
func fromCrash(route provider.Route, model string, err error) error {
	if crash, ok := errors.AsType[*transport.CrashError](err); ok {
		return transport.Refused{Route: route, Model: model}.Transport(context.Background(), crash)
	}
	return nil
}

// kept loads the Codex thread metadata persisted on the session record.
func (c *Codex) kept(ctx context.Context, cfg *config.Config, session string) Bound {
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return Bound{}
	}
	record, err := store.Get(ctx, session)
	if err != nil {
		return Bound{}
	}
	return boundOf(record)
}

// boundOf decodes the Bound Codex thread metadata from a session record.
func boundOf(record *sessionsv1.Session) Bound {
	var held map[string]json.RawMessage
	if record.GetModelConfig() == "" || json.Unmarshal([]byte(record.GetModelConfig()), &held) != nil {
		return Bound{}
	}
	var found Bound
	json.Unmarshal(held[codexappconfig.ThreadKey], &found)
	return found
}

// keep persists or clears the bound Codex thread metadata on the session and profile thread index.
func (c *Codex) keep(ctx context.Context, cfg *config.Config, session string, thread Bound) {
	c.index.put(cfg, session, thread)
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return
	}
	var value any
	if thread.ID != "" {
		value = thread
	}
	err = store.Update(ctx, session, sessions.Change{ModelConfig: map[string]any{codexappconfig.ThreadKey: value}})
	if err != nil && (thread.ID != "" || connect.CodeOf(err) != connect.CodeNotFound) {
		log.Warn().Str("session", session).Err(err).Msg("Failed to save Codex thread binding on session")
	}
}

// directory returns the session working directory, or empty if unavailable.
func (c *Codex) directory(ctx context.Context, cfg *config.Config, session string) string {
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return ""
	}
	record, err := store.Get(ctx, session)
	if err != nil {
		return ""
	}
	return record.GetDirectory()
}

// title returns the trimmed session title, or empty if unset.
func (c *Codex) title(ctx context.Context, cfg *config.Config, session string) string {
	store, err := c.sessions.Of(cfg)
	if err != nil {
		return ""
	}
	record, err := store.Get(ctx, session)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(record.GetTitle())
}

// params builds ThreadParams from profile configuration, route reachability, and delegated MCP server settings.
func params(cfg *config.Config, how reach, model, folder string, servers map[string]any) appserver.ThreadParams {
	settings := map[string]any{
		"sandbox_workspace_write.network_access": cfg.GetBool(codexappconfig.Network),
		"web_search":                             cfg.GetString(codexappconfig.Search),
	}
	if cfg.GetString(codexappconfig.Compaction) == codexappconfig.Off {
		settings["model_auto_compact_token_limit"] = int64(math.MaxInt64)
	}
	maps.Copy(settings, how.config)
	maps.Copy(settings, servers)
	return appserver.ThreadParams{Model: model, ModelProvider: how.provider, Cwd: folder, ApprovalPolicy: cfg.GetString(codexappconfig.Asks),
		Sandbox: cfg.GetString(codexappconfig.Sandbox), Config: settings}
}

// handing: tracks an MCP server delegated to Codex and its config hash.
type handing struct {
	codex, mark string
}

// reclaim records why icebath took back management of a delegated MCP server and the config hash at failure time.
type reclaim struct {
	reason, mark string
}

// opening captures resolved thread parameters, delegated MCP servers, offered tools, and change-detection hashes.
type opening struct {
	params      appserver.ThreadParams
	handed      map[string]handing
	offered     []appserver.DynamicTool
	names       map[string]string
	mark, shape string
	how         reach
	model       string
	folder      string
	said        string
	tools       []map[string]any
	servers     handover
}

// opening builds the thread startup configuration from current settings, tools, and MCP server delegation rules.
func (t *thread) opening(ctx context.Context, cfg *config.Config, how reach, model, folder, said string, definitions []map[string]any) opening {
	o := opening{how: how, model: model, folder: folder, said: said, tools: definitions, servers: t.c.handover(ctx, cfg, folder)}
	return t.made(cfg, o)
}

// made filters out reclaimed MCP servers with unchanged settings and recomputes tool offers and thread hashes.
func (t *thread) made(cfg *config.Config, o opening) opening {
	t.mu.Lock()
	reclaimed := maps.Clone(t.reclaimed)
	t.mu.Unlock()
	parts, settings := byServer(o.servers.config)
	withheld := map[string]bool{}
	for name, on := range o.servers.withheld {
		if on {
			withheld[name] = true
		}
	}
	o.handed = map[string]handing{}
	var handed []HandedServer
	var changed []string
	for _, server := range o.servers.report.Handed {
		part := parts[server.Codex]
		delete(parts, server.Codex)
		mark := partMark(part)
		if back, ok := reclaimed[server.Name]; ok {
			if back.mark == mark {
				for path := range part {
					delete(o.servers.config, path)
				}
				delete(o.servers.withheld, server.Name)
				delete(withheld, server.Name)
				o.servers.report.Kept = append(o.servers.report.Kept, KeptServer{Name: server.Name, Reason: back.reason})
				continue
			}
			changed = append(changed, server.Name)
		}
		handed = append(handed, server)
		o.handed[server.Name] = handing{codex: server.Codex, mark: mark}
		withheld[server.Name] = true
		maps.Copy(settings, part)
	}
	o.servers.report.Handed = handed
	// Retry delegation when a previously reclaimed server's configuration has changed.
	if len(changed) > 0 {
		t.mu.Lock()
		for _, name := range changed {
			delete(t.reclaimed, name)
		}
		t.mu.Unlock()
	}
	// Preserve any unindexed server settings untouched.
	for _, part := range parts {
		maps.Copy(settings, part)
	}
	o.offered, o.names = t.c.offer(cfg, o.tools, withheld)
	o.mark = toolsMark(o.offered)
	o.params = params(cfg, o.how, o.model, o.folder, settings)
	// Restrict built-in Codex commands to read-only with approvals when the session hides command-execution tools.
	if !t.c.commandsOffered(o.tools) {
		o.params.Sandbox, o.params.ApprovalPolicy = codexappconfig.ReadOnly, codexappconfig.Untrusted
	}
	o.shape = shapeOf(o.params, o.said, o.mark, o.how)
	return o
}

// takeBack reclaims failed MCP servers for icebath for the rest of the session and rebuilds the thread opening without them.
func (t *thread) takeBack(cfg *config.Config, o opening, reasons map[string]string) opening {
	t.mu.Lock()
	if t.reclaimed == nil {
		t.reclaimed = map[string]reclaim{}
	}
	for name, reason := range reasons {
		t.reclaimed[name] = reclaim{reason: reason, mark: o.handed[name].mark}
		delete(t.serversLooked, name)
	}
	t.mu.Unlock()
	return t.made(cfg, o)
}

// byServer partitions mcp_servers thread config entries by Codex server name while preserving non-MCP settings.
func byServer(config map[string]any) (map[string]map[string]any, map[string]any) {
	const key = "mcp_servers"
	parts, rest := map[string]map[string]any{}, map[string]any{}
	add := func(name, path string, value any) {
		if parts[name] == nil {
			parts[name] = map[string]any{}
		}
		parts[name][path] = value
	}
	for path, value := range config {
		if table, ok := value.(map[string]any); ok && path == key {
			for name, entry := range table {
				add(name, key+"."+name, entry)
			}
			continue
		}
		if name, ok := strings.CutPrefix(path, key+"."); ok {
			name, _, _ = strings.Cut(name, ".")
			add(name, path, value)
			continue
		}
		rest[path] = value
	}
	return parts, rest
}

// partMark hashes a single MCP server's configuration map for change detection.
func partMark(part map[string]any) string {
	data, _ := json.Marshal(part)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:12])
}

// withPlugins merges plugin override settings into thread settings without mutating the input map.
func withPlugins(settings, plugins map[string]any) map[string]any {
	if len(plugins) == 0 {
		return settings
	}
	out := maps.Clone(settings)
	if out == nil {
		out = map[string]any{}
	}
	maps.Copy(out, plugins)
	return out
}

// shapeOf hashes the mutable thread parameters, instructions, tool mark, and auth mode to detect when a running thread needs restarting.
func shapeOf(p appserver.ThreadParams, instructions, tools string, how reach) string {
	settings, _ := json.Marshal(p.Config)
	sum := sha256.Sum256([]byte(strings.Join([]string{p.Model, p.ModelProvider, p.Cwd, p.ApprovalPolicy, p.Sandbox, string(settings), instructions,
		tools, fmt.Sprint(how.own)}, "\x00")))
	return hex.EncodeToString(sum[:12])
}

// toolsMark hashes the thread's offered dynamic tools so changes trigger starting a fresh thread.
func toolsMark(tools []appserver.DynamicTool) string {
	data, _ := json.Marshal(tools)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:12])
}
