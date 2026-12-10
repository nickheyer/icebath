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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long the release of a program looked at is trusted while the program file stays the same, and how long a short ask of the program
// may take
const (
	versionKept = 10 * time.Minute
	askWait     = 30 * time.Second
)

// Model provider of Codex that stands for the provider of the route when Codex reaches it with icebath's key
const ownProvider = "icebath"

// A Codex thread bound to a session in what the session's record keeps: the thread, the folder of Codex it is kept in, and the tools it
// was started with, which it keeps for its life
type Bound struct {
	ID     string `json:"id"`
	Folder string `json:"folder"`
	Tools  string `json:"tools"`
}

// A call of icebath's tools a turn waits on: the call as the agent runs it, and where its answer goes
type waiting struct {
	call   *sessionsv1.ToolCall
	answer chan appserver.ToolCallAnswer
}

// One thing the program sent while a turn of the session runs or waits on icebath's tools: a notification, or a call of icebath's tools
type incoming struct {
	method string
	params json.RawMessage
	call   *waiting
}

// What came in for the turn, in the order it came, which the turn takes as it goes. Never blocks whoever puts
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

// The oldest thing waiting, false when nothing waits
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

// The Codex app of one session: its app server, its Codex thread and the turn under way
type thread struct {
	c       *Codex
	profile string
	session string
	// One request of the session at a time
	running sync.Mutex

	mu   sync.Mutex
	prog *appserver.Program
	// Counts the app servers started for the session, so what a retired one still sends is told apart
	gen int
	// What the program was started with, and the release it is
	launch  string
	version appserver.Version
	// Fingerprint of the token the program was signed in with, empty while it was handed none
	signed string
	// Route and settings of the session's last request, which renew the sign-in and answer the asks of the program between requests
	route provider.Route
	cfg   *config.Config
	// What the session's turn gives the program's asks: approvals, questions, guidance
	host *provider.Session
	// The thread, whether it is loaded in the program running now, what it was started or resumed with, and the model it runs on
	id     string
	loaded bool
	shape  string
	model  string
	// Names of icebath's tools by the names the thread loaded was offered them under, and the MCP servers handed to it by their names in
	// icebath, keyed by their names in Codex
	names  map[string]string
	handed map[string]string
	// Plugins of Codex installed and on, by id, each with whether Codex says it can be used, as the app server of generation pluginsGen
	// listed them
	plugins    map[string]bool
	pluginsGen int
	// Generation of the app server whose list of MCP servers the servers handed to its thread were looked up in, and the mark of the
	// settings each was looked up with, by its name in icebath
	serversGen    int
	serversLooked map[string]string
	// MCP servers handed to Codex that icebath runs for the session after all, as Codex refused or did not start them, by name
	reclaimed map[string]reclaim
	// When the program last served a request, and whether one is being served now
	used      time.Time
	streaming bool
	// The turn under way, also while it waits on icebath's tools, when it began, and what came in for it
	turn   string
	opened time.Time
	inbox  *inbox
	// Calls of icebath's tools the turn waits on, in the order the thread made them
	waits []*waiting
	// Asks of the program being answered, by the id the program gave each, each with what stops it
	asking map[string]context.CancelFunc
	// Tokens of the thread in all as the program last told them, the input of its last request, the model's window, and what the
	// requests of the pass running took
	total     appserver.Tokens
	totals    bool
	lastInput int64
	window    int64
	spent     appserver.Tokens
	// Limits of the account as the program last told them, when it told them, and whether the agent was told them since
	limits     *appserver.RateLimitSnapshot
	limitsAt   time.Time
	limitsTold bool
	// Speed tier the thread was last asked to run at, and whether one was ever asked
	tier  string
	tiers bool
	// Times Codex compacted the thread here
	compactions int
	// Changes of files the thread asked leave for, by the item that makes them
	changes map[string][]appserver.Change
	// Warnings of the program already shown
	warned map[string]bool
}

// idleEnd returns when the app server outlives the limit, and whether one runs.
func (t *thread) idleEnd(idle time.Duration) (time.Time, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.prog == nil {
		return time.Time{}, false
	}
	if idle <= 0 || t.streaming || t.used.IsZero() {
		return time.Time{}, true
	}
	// Tools may run long, so a turn waiting on them counts a quarter of its wait
	if t.turn != "" {
		if idle > math.MaxInt64/4 {
			return time.Time{}, true
		}
		idle *= 4
	}
	return t.used.Add(idle), true
}

// Ends the session's app server, everything waiting on it answered as given up: the thread is taken up again by the next request. The
// program ended, nil when none ran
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
	go prog.Close()
	return prog
}

// The program the profile runs the Codex app with: the one its settings name, otherwise the one the package manager finds, installed now
// when the settings allow. An error that says what to do when there is none
func (c *Codex) program(ctx context.Context, cfg *config.Config) (string, error) {
	return c.find(ctx, cfg, cfg.GetBool(codexappconfig.Install))
}

// The program Program names, otherwise the one the package manager keeps, installed now when install says so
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
		return "", fmt.Errorf("There is no program %s on this computer, which Program of the Codex app names. Name another in Codex app settings in /providers, or "+
			"leave it empty for the one icebath installs.", named)
	}
	if found := c.packages.Host().Program(ctx, cfg, codexappconfig.Name, codexappconfig.Name, install); found != "" {
		return found, nil
	}
	switch {
	case install:
		return "", errors.New("Codex is not on this computer and could not be installed. Install it in Codex app settings in /providers, then send your message " +
			"again.")
	case cfg.GetBool(codexappconfig.Install):
		return "", errors.New("Codex is not on this computer yet. It is installed when a session first needs it, or install it now in " +
			"Codex app settings in /providers.")
	}
	return "", errors.New("Codex is not on this computer. Install it in Codex app settings in /providers, or turn on Install there.")
}

// Release of the program, read once while the program file stays the same, and on each look while it changed a moment ago, as an update
// may put another file in its place with the same time. An error when it does not run, names no release or is older than the runtime takes
func (c *Codex) release(ctx context.Context, cfg *config.Config, command string) (appserver.Version, error) {
	if _, err := os.Stat(command); err != nil {
		return appserver.Version{}, fmt.Errorf("The program %s can't be read: %v.", command, err)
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
		return seen.version, fmt.Errorf("Codex %s is older than %s, the oldest the Codex app takes. Update it in /programs, or with the tool that "+
			"installed it.", seen.version, appserver.Least)
	}
	return seen.version, nil
}

// Folder Codex keeps its threads and settings in for the profile: the one its settings name, otherwise what CODEX_HOME names, otherwise
// .codex in the home folder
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

// Log file of the profile the app servers write their standard error to
func logPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "logs", codexappconfig.LogName)
}

// The ChatGPT account a token signs in, empty for a token that is no ChatGPT sign-in
func chatGPTAccount(token string) string {
	auth, _ := credentials.Claims(token)["https://api.openai.com/auth"].(map[string]any)
	id, _ := auth["chatgpt_account_id"].(string)
	return strings.TrimSpace(id)
}

// The plan a ChatGPT token names, nil when it names none
func chatGPTPlan(token string) *string {
	auth, _ := credentials.Claims(token)["https://api.openai.com/auth"].(map[string]any)
	if plan, _ := auth["chatgpt_plan_type"].(string); strings.TrimSpace(plan) != "" {
		return &plan
	}
	return nil
}

// Short mark of a secret that tells two apart
func fingerprint(secret string) string {
	if secret == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:8])
}

// How Codex reaches the route's provider: signed in with the ChatGPT token the route carries, with Codex's own sign-in, or through a model
// provider of its own made for the route, the key handed with the thread's settings
type reach struct {
	// Codex's own sign-in, which icebath hands nothing
	own bool
	// ChatGPT token and its account, for a sign-in of ChatGPT
	token, account string
	// Model provider and the settings that make it, for a route Codex reaches with a key or none
	provider string
	config   map[string]any
}

// How Codex reaches the route's provider as the profile's settings say, an error in words for a route Codex can't reach
func (c *Codex) reaching(cfg *config.Config, route provider.Route) (reach, error) {
	if cfg.GetString(codexappconfig.SignIn) == codexappconfig.ByCodex {
		return reach{own: true}, nil
	}
	if route.Sign != nil {
		return reach{}, fmt.Errorf("%s signs its requests itself, as AWS does, which Codex can't do, so the Codex app can't run it. Pick another "+
			"request format for it in /providers.", route.Provider)
	}
	native := provider.ModeForURL(route.BaseURL)
	if spec, ok := c.providers.RouteSpec(route); ok && native == "" {
		native = spec.Mode
	}
	if format, refused := Unreachable(native); refused {
		return reach{}, fmt.Errorf("Codex reaches models over the OpenAI responses API alone, and %s takes %s, so the Codex app can't run it. "+
			"Pick another request format for it in /providers, or set Sign-in in Codex app settings in /providers to Codex's own.", route.Provider, format)
	}
	if account := chatGPTAccount(route.APIKey); account != "" {
		r := reach{token: route.APIKey, account: account}
		if base := strings.TrimRight(route.BaseURL, "/"); base != "" && !provider.OfficialCodex(base) {
			r.config = map[string]any{"chatgpt_base_url": strings.TrimSuffix(base, "/codex") + "/"}
		}
		return r, nil
	}
	if strings.TrimSpace(route.BaseURL) == "" {
		return reach{}, fmt.Errorf("%s has no address for Codex to reach. Set its Base URL in /providers.", route.Provider)
	}
	made := map[string]any{"name": cmp.Or(route.Provider, ownProvider), "base_url": strings.TrimRight(route.BaseURL, "/"), "wire_api": "responses"}
	if len(route.Headers) > 0 {
		headers := map[string]any{}
		for name, value := range route.Headers {
			headers[name] = value
		}
		made["http_headers"] = headers
	}
	// The key goes with the thread's settings over the pipe, never in an environment the commands Codex runs inherit
	if key := strings.TrimSpace(route.APIKey); key != "" {
		made["experimental_bearer_token"] = key
	}
	return reach{provider: ownProvider, config: map[string]any{"model_providers." + ownProvider: made}}, nil
}

// The session's app server running, started now when none runs or when what it would be started with changed, and signed in as the route
// needs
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
		t.retire("The Codex app server of the session starts again, as what it runs with changed.")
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

// Tells the measures of an app server that ended while it served the session, rather than being ended by icebath
func (t *thread) watch(prog *appserver.Program, gen int) {
	<-prog.Done()
	t.mu.Lock()
	unexpected := t.gen == gen
	t.mu.Unlock()
	if !unexpected {
		return
	}
	said := prog.Tail(3)
	log.Warn().Str("session", t.session).Str("said", said).Msg("The Codex app server of the session ended by itself")
	t.c.told(Event{Kind: Exited, Profile: t.profile, Failure: said})
	t.retire("")
}

// Signs the program in as the route needs: with the ChatGPT token the route carries, handed again whenever icebath renewed it; with
// Codex's own sign-in, which must be there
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
			return own(route, provider.ErrAuth, "Codex did not accept the "+route.Provider+" ChatGPT sign-in: "+strs.Full(err.Error()))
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
			return own(route, provider.ErrServer, "Codex did not say what it is signed in with: "+strs.Full(err.Error()))
		}
		if account.Account == nil && account.RequiresOpenAIAuth {
			return own(route, provider.ErrAuth, "Codex is not signed in. Sign in with /codex signin, or use the "+route.Provider+
				" account by setting Sign-in to The provider's account in Codex app settings in /providers.")
		}
		t.mu.Lock()
		t.signed = "own"
		t.mu.Unlock()
	}
	return nil
}

// A failure of the request in icebath's own words
func own(route provider.Route, kind provider.ErrorKind, message string) *provider.APIError {
	return &provider.APIError{Provider: route.Provider, Model: route.Model, Kind: kind, Message: message, Own: true}
}

// The Codex thread the session's record keeps, nothing when it keeps none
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

// The Codex thread a session's record keeps, nothing when it keeps none
func boundOf(record *sessionsv1.Session) Bound {
	var held map[string]json.RawMessage
	if record.GetModelConfig() == "" || json.Unmarshal([]byte(record.GetModelConfig()), &held) != nil {
		return Bound{}
	}
	var found Bound
	json.Unmarshal(held[codexappconfig.ThreadKey], &found)
	return found
}

// Keeps the Codex thread with the session's record, so the session goes on with it after icebath starts again, or forgets it for an empty
// id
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
		log.Warn().Str("session", session).Err(err).Msg("Could not keep the Codex thread with the session")
	}
}

// Folder the session works in, as its record keeps it. Empty when it can't be read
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

// Title of the session, empty when it has none yet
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

// What a thread is started with besides its instructions and tools: the model, how Codex reaches it, the session's folder, the sandbox,
// when Codex asks, the settings of Codex the profile sets, and the settings of the MCP servers handed to Codex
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

// An MCP server handed to the thread: its name in Codex, and the mark of the thread's settings that are its own
type handing struct {
	codex, mark string
}

// An MCP server handed to Codex that icebath runs for the session after all: why, as the report of what the thread is handed says it, and
// the mark of the settings it was handed with, so it is handed again once they change
type reclaim struct {
	reason, mark string
}

// What a thread of the session is opened with: its settings with the MCP servers handed to Codex, the tools it is offered under the names
// Codex takes, and the marks of its tools and of all of it. What it is made of is kept, so it is made again without the servers Codex
// refuses or does not start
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

// What the thread is opened with as the profile's settings and the request say, with the profile's MCP servers as MCP servers in Codex app
// settings hands them to Codex
func (t *thread) opening(ctx context.Context, cfg *config.Config, how reach, model, folder, said string, definitions []map[string]any) opening {
	o := opening{how: how, model: model, folder: folder, said: said, tools: definitions, servers: t.c.handover(ctx, cfg, folder)}
	return t.made(cfg, o)
}

// The opening made of what it keeps: every server handed to Codex but those the session runs with icebath after all while their settings
// stay the same, which go back to icebath in the hand-over and its report, the tools of each handed server withheld from the thread and
// the tools of the others offered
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
	// A server whose settings changed since Codex refused or did not start it is handed again as they are now
	if len(changed) > 0 {
		t.mu.Lock()
		for _, name := range changed {
			delete(t.reclaimed, name)
		}
		t.mu.Unlock()
	}
	// Settings of a server the report names none for go as they are
	for _, part := range parts {
		maps.Copy(settings, part)
	}
	o.offered, o.names = t.c.offer(cfg, o.tools, withheld)
	o.mark = toolsMark(o.offered)
	o.params = params(cfg, o.how, o.model, o.folder, settings)
	// A session offered no tool that runs commands has the commands Codex runs of itself kept to reading and each asked of the user, as
	// the tools that run code are held back beside it
	if !t.c.commandsOffered(o.tools) {
		o.params.Sandbox, o.params.ApprovalPolicy = codexappconfig.ReadOnly, codexappconfig.Untrusted
	}
	o.shape = shapeOf(o.params, o.said, o.mark, o.how)
	return o
}

// The servers named run with icebath for the rest of the session, each for the reason given with it, and the opening made again without
// them. A server handed again once its settings changed is looked up in Codex's list again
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

// The thread settings of the MCP servers handed to Codex by each server's name in Codex, and the other settings. A server's settings are its
// table under mcp_servers.<name>, or settings of it under mcp_servers.<name>.<key>; a table of every server under mcp_servers is taken apart
// into a table for each, so none replaces the servers of Codex's own settings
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

// Mark of the thread settings of one server, which changes with any of them
func partMark(part map[string]any) string {
	data, _ := json.Marshal(part)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:12])
}

// The thread settings with the plugin settings added, the settings left as they are when there are none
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

// What a thread was started with, which a change of has the next request take it up again: everything but its tools, which have a mark of
// their own
func shapeOf(p appserver.ThreadParams, instructions, tools string, how reach) string {
	settings, _ := json.Marshal(p.Config)
	sum := sha256.Sum256([]byte(strings.Join([]string{p.Model, p.ModelProvider, p.Cwd, p.ApprovalPolicy, p.Sandbox, string(settings), instructions,
		tools, fmt.Sprint(how.own)}, "\x00")))
	return hex.EncodeToString(sum[:12])
}

// Mark of the tools a thread is offered, which the thread keeps for its life
func toolsMark(tools []appserver.DynamicTool) string {
	data, _ := json.Marshal(tools)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:12])
}
