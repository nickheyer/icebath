package transport

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/acp"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Default timeouts for ACP prompt requests and model discovery.
const (
	answerWait = 15 * time.Minute
	modelsWait = 20 * time.Second
)

// registrant implements the ACP transport for local CLI providers over stdio.
type registrant struct {
	config    *config.Config
	providers *provider.Registry
	sessions  *sessions.Registry
	tools     *tools.Registry
	approvals *approvals.Approvals
	terminal  *terminal.Terminal
	skills    *skills.Registry
	// Spawns the ACP subprocess for a request.
	start func(ctx context.Context, l launch) (*process, error)
	// Active subprocesses tracked so none outlive icebath.
	running programs
	// Cached --help probe results keyed by executable path.
	probed sync.Map
	// Short-lived PATH lookup cache.
	seen sightings
}

// Maximum wait for killed subprocesses during Close.
const goneWait = 3 * time.Second

// programs tracks live subprocesses until they exit.
type programs struct {
	mu   sync.Mutex
	held map[*process]struct{}
	// True once Close begins; newly started processes are killed immediately.
	closed bool
}

// started spawns a process and tracks it until exit.
func (r *registrant) started(ctx context.Context, l launch) (*process, error) {
	p, err := r.start(ctx, l)
	if err != nil {
		return nil, err
	}
	r.running.mu.Lock()
	closed := r.running.closed
	if !closed {
		if r.running.held == nil {
			r.running.held = map[*process]struct{}{}
		}
		r.running.held[p] = struct{}{}
	}
	r.running.mu.Unlock()
	if closed {
		if p.stop != nil {
			p.stop()
		}
		if p.kill != nil {
			p.kill()
		}
		return nil, errors.New("ACP transport is shutting down.")
	}
	go func() {
		defer transport.Recovered("forgetting an ended ACP provider process")
		<-p.done
		r.running.mu.Lock()
		delete(r.running.held, p)
		r.running.mu.Unlock()
	}()
	return p, nil
}

// Close kills all active ACP subprocesses and waits up to goneWait for them to exit.
func (r *registrant) Close() error {
	r.running.mu.Lock()
	r.running.closed = true
	left := slices.Collect(maps.Keys(r.running.held))
	r.running.mu.Unlock()
	for _, p := range left {
		if p.kill != nil {
			p.kill()
		}
	}
	gone := time.After(goneWait)
	for _, p := range left {
		select {
		case <-p.done:
		case <-gone:
			return fmt.Errorf("%s did not exit within %s after SIGKILL", strs.Count(len(left), "process"), goneWait)
		}
	}
	return nil
}

// PATH cache TTL (kept short so newly installed binaries appear quickly) and entry limit.
const (
	seenFor  = 2 * time.Second
	seenMost = 64
)

// sightings caches recent executable lookups.
type sightings struct {
	mu   sync.Mutex
	held map[sought]sighting
}

// sought keys a cached executable lookup by command, environment expansion, and PATH.
type sought struct {
	command, named, home, path, extensions string
}

// sighting stores a cached executable lookup result and timestamp.
type sighting struct {
	at    time.Time
	found string
	ok    bool
}

// look resolves command via provider.Locate using a short-lived cache.
func (r *registrant) look(command string, lookup func(name string) (string, bool)) (string, bool) {
	env := func(name string) string {
		value, _ := lookup(name)
		return value
	}
	k := sought{command: command, named: os.Expand(command, env), home: fsx.ExpandFrom("~", env), path: os.Getenv("PATH"),
		extensions: os.Getenv("PATHEXT")}
	now := time.Now()
	r.seen.mu.Lock()
	if hit, ok := r.seen.held[k]; ok && now.Sub(hit.at) < seenFor {
		r.seen.mu.Unlock()
		return hit.found, hit.ok
	}
	r.seen.mu.Unlock()
	found, located := provider.Locate(command, lookup)
	r.seen.mu.Lock()
	defer r.seen.mu.Unlock()
	for other, hit := range r.seen.held {
		if now.Sub(hit.at) >= seenFor {
			delete(r.seen.held, other)
		}
	}
	if r.seen.held == nil {
		r.seen.held = map[sought]sighting{}
	}
	if len(r.seen.held) < seenMost {
		r.seen.held[k] = sighting{at: now, found: found, ok: located}
	}
	return found, located
}

// Register registers the ACP transport, credential checks, model catalog, and server shutdown hook.
func Register(registry *transport.Registry, creds *credentials.Registry, catalog *models.Registry, cfg *config.Config,
	providers *provider.Registry, stores *sessions.Registry, toolset *tools.Registry, served *server.Registry,
	gate *approvals.Approvals, shells *terminal.Terminal, skillSet *skills.Registry) {
	r := &registrant{config: cfg, providers: providers, sessions: stores, tools: toolset, approvals: gate, terminal: shells,
		skills: skillSet, start: start}
	registry.Register(r)
	creds.Register(r)
	catalog.Register(r)
	served.Register(r)
}

// Mount is a no-op; registration on the server ensures Close runs on shutdown.
func (r *registrant) Mount(*connect.Server) {}

func (r *registrant) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{
		provider.ModeACP: func(route provider.Route) (provider.Client, error) { return &client{r: r, route: route}, nil },
	}
}

// instance resolves the provider instance from config, spec defaults, or an explicit route command.
func (r *registrant) instance(cfg *config.Config, route provider.Route) (provider.Instance, error) {
	if instance, ok := r.providers.Instance(cfg, route.Provider); ok {
		return instance, nil
	}
	if spec, ok := r.providers.Spec(cmp.Or(route.Spec, route.Provider)); ok && (spec.Mode == provider.ModeACP || spec.ProcessCommand != "") {
		view := cfg.View(providerconfig.Key).View(spec.Name)
		if spec.Resolve != nil {
			spec = spec.Resolve(spec, view)
		}
		return provider.Instance{ID: spec.Name, Spec: spec, Known: true, Settings: view}, nil
	}
	if route.Command != "" {
		name := filepath.Base(route.Command)
		return provider.Instance{ID: cmp.Or(route.Provider, name), Spec: provider.Spec{Name: cmp.Or(route.Spec, name), DisplayName: name,
			Mode: provider.ModeACP}, Settings: cfg.View(providerconfig.Key).View(cmp.Or(route.Provider, name))}, nil
	}
	return provider.Instance{}, &provider.APIError{Provider: route.Provider, Model: route.Model, Kind: provider.ErrInvalidRequest, Own: true,
		Message: "Provider " + route.Provider + " is no longer configured in this profile. Pick another model with /model."}
}

// Credential reports an external OAuth credential whenever the ACP binary exists on PATH.
func (r *registrant) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Provider.Spec.Mode != provider.ModeACP {
		return credentials.Credential{}, false
	}
	command, _, err := account.Provider.Launch(account.Provider.Settings.LookupEnv)
	if err != nil || command == "" {
		return credentials.Credential{}, false
	}
	found, ok := r.look(command, account.Provider.Settings.LookupEnv)
	if !ok {
		return credentials.Credential{}, false
	}
	return credentials.Credential{Auth: provider.AuthOAuth, Origin: credentials.External, Source: found}, true
}

// Why explains why an ACP provider is unavailable (invalid args, missing command, or binary not found).
func (r *registrant) Why(account credentials.Account) (string, bool) {
	if account.Provider.Spec.Mode != provider.ModeACP {
		return "", false
	}
	command, _, err := account.Provider.Launch(account.Provider.Settings.LookupEnv)
	switch {
	case err != nil:
		return err.Error(), true
	case command == "":
		return "No command configured. Set Command in the provider settings in /providers.", true
	}
	if _, ok := r.look(command, account.Provider.Settings.LookupEnv); ok {
		return "", false
	}
	return "Executable " + command + " was not found. " + missing(account.Provider), true
}

// Kinds returns nil so List handles any ACP route regardless of provider kind.
func (r *registrant) Kinds() []string { return nil }

// List starts a temporary ACP session without file access to query the provider's available models.
func (r *registrant) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	cfg, route := env.Config, env.Route
	if route.Mode != provider.ModeACP {
		return nil, false
	}
	instance, err := r.instance(cfg, route)
	if err != nil {
		return nil, false
	}
	asking, cancel := context.WithTimeout(ctx, modelsWait)
	defer cancel()
	dir, err := os.UserHomeDir()
	if err != nil {
		return nil, false
	}
	s, err := r.open(asking, cfg, route, instance, openOptions{dir: dir})
	if err != nil {
		return nil, false
	}
	defer s.close()
	offered := s.listed()
	return offered, len(offered) > 0
}

type client struct {
	r     *registrant
	route provider.Route
}

func (c *client) Route() provider.Route { return c.route }

// location returns the session working directory (falling back to the user's home directory) and client surface name.
func (r *registrant) location(ctx context.Context, cfg *config.Config, request *provider.Request) (dir, source string) {
	source = strings.TrimSpace(request.Source)
	if request.Session != nil && request.Session.Folder != "" {
		if info, err := os.Stat(request.Session.Folder); err == nil && info.IsDir() {
			dir = request.Session.Folder
		}
	}
	if request.SessionID != "" && r.sessions != nil && (dir == "" || source == "") {
		if store, err := r.sessions.Of(cfg); err == nil {
			if kept, err := store.Get(ctx, request.SessionID); err == nil {
				if dir == "" {
					if info, err := os.Stat(kept.GetDirectory()); err == nil && info.IsDir() {
						dir = kept.GetDirectory()
					}
				}
				if source == "" {
					source = sessions.Surface(kept)
				}
			}
		}
	}
	if dir == "" {
		dir, _ = os.UserHomeDir()
	}
	return dir, source
}

// Stream runs an ACP subprocess for one request, streaming text/reasoning deltas and extracting tool calls.
func (c *client) Stream(ctx context.Context, request *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	cfg := request.Config
	if cfg == nil {
		cfg = c.r.config
	}
	instance, err := c.r.instance(cfg, c.route)
	if err != nil {
		return nil, err
	}
	asked, err := prompt(request.Messages, request.Tools, request.Format)
	if err != nil {
		return nil, err
	}
	until := time.Now().Add(answerWait)
	if !request.Deadline.IsZero() && request.Deadline.Before(until) {
		until = request.Deadline
	}
	ctx, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	dir, source := c.r.location(ctx, cfg, request)
	s, err := c.r.open(ctx, cfg, c.route, instance, openOptions{
		dir:       dir,
		files:     true,
		sessionID: request.SessionID,
		source:    source,
		host:      request.Session,
		fn:        fn,
	})
	if err != nil {
		return nil, err
	}
	defer s.close()
	// Skip model selection when the route uses the provider kind name as a placeholder.
	if model := strings.TrimSpace(strings.TrimPrefix(c.route.Model, c.route.Provider+"/")); model != "" && model != instance.Spec.Name {
		s.pick(ctx, model)
	}
	var ended acp.PromptResponse
	err = s.call(ctx, acp.MethodSessionPrompt, acp.PromptRequest{SessionID: s.state.SessionID, Prompt: []acp.ContentBlock{acp.TextBlock(asked)}},
		&ended)
	// Ignore trailing updates after the prompt completes.
	s.mu.Lock()
	s.over = true
	if err != nil {
		sessionID := s.state.SessionID
		s.mu.Unlock()
		// Notify the subprocess on cancellation before closing.
		if ctx.Err() != nil {
			s.conn.Notify(acp.MethodSessionCancel, acp.SessionNamed{SessionID: sessionID})
		}
		return nil, err
	}
	written, thought, told := s.text.String(), s.thought.String(), s.told
	s.mu.Unlock()
	calls, text := extract(written)
	// Flush any buffered prefix that did not form a complete <tool_call>.
	if len(calls) == 0 && told < len(written) && fn != nil {
		fn(provider.StreamEvent{Kind: provider.EventTextDelta, Text: written[told:]})
	}
	response := &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text, Reasoning: strings.TrimSpace(thought),
		ToolCalls: calls}, FinishReason: "stop"}
	switch {
	case len(calls) > 0:
		response.FinishReason = "tool_calls"
	case ended.StopReason == acp.StopMaxTokens || ended.StopReason == acp.StopMaxTurnRequests:
		response.FinishReason = "length"
	case ended.StopReason == acp.StopRefusal:
		response.FinishReason = "content_filter"
	}
	if used := ended.Usage; used != nil {
		response.Usage = spent(*used)
	}
	return response, nil
}

// spent converts ACP usage metrics, subtracting cached tokens from Input when TotalTokens already includes them separately.
func spent(used acp.Usage) *provider.Usage {
	count := func(n *int) int64 {
		if n == nil {
			return 0
		}
		return int64(*n)
	}
	out := &provider.Usage{Input: int64(used.InputTokens), Output: int64(used.OutputTokens), CacheRead: count(used.CachedReadTokens),
		CacheWrite: count(used.CachedWriteTokens), Reasoning: count(used.ThoughtTokens)}
	if cached := out.CacheRead + out.CacheWrite; cached > 0 && int64(used.TotalTokens) < out.Input+out.Output+cached {
		out.Input = max(out.Input-cached, 0)
	}
	return out
}
