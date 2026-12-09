package transport

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/acp"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest a program is given for one request, from its start to the end of its answer, where the request names no end of its own, and
// for telling the models it offers
const (
	answerWait = 15 * time.Minute
	modelsWait = 20 * time.Second
)

// Providers that are programs of this computer speaking the Agent Client Protocol on their standard streams, such as the Copilot CLI:
// each request starts the program, has it make a session and answer one prompt that carries the whole of what was said, and ends it
type registrant struct {
	config    *config.Config
	providers *provider.Registry
	sessions  *sessions.Registry
	tools     *tools.Registry
	// Starts the program of a request
	start func(ctx context.Context, l launch) (*process, error)
	// The programs started that have not ended yet, so none outlives icebath
	running programs
	// What the help of each program said of the protocol, by the program
	probed sync.Map
	// Where the programs of providers were found on the search path a moment ago
	seen sightings
}

// How long icebath waits on its way out for the programs it killed to be gone
const goneWait = 3 * time.Second

// The programs a registrant started that have not ended yet
type programs struct {
	mu   sync.Mutex
	held map[*process]struct{}
	// Whether icebath is on its way out, so a program started from now on is killed as it starts
	closed bool
}

// Starts the program of a request and keeps it until it ended, so Close finds it should it still run then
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
		if p.kill != nil {
			p.kill()
		}
		return p, nil
	}
	go func() {
		<-p.done
		r.running.mu.Lock()
		delete(r.running.held, p)
		r.running.mu.Unlock()
	}()
	return p, nil
}

// Kills every program that has not ended as icebath goes, one still being given time to end among them, and waits a moment for them to
// be gone, so no program a provider started is left running with nothing to talk to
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
			return fmt.Errorf("%s still ran %s after they were killed", strs.Count(len(left), "program"), goneWait)
		}
	}
	return nil
}

// How long a lookup of a provider's program on the search path answers the lookups after it, as a page that lists the providers asks of
// each of them several times in one read and reads again within seconds; short, as a user may install the program while the page is
// open. And the most lookups kept at once
const (
	seenFor  = 2 * time.Second
	seenMost = 64
)

// Lookups of the programs of providers on this process's search path made a moment ago, by what each was made for
type sightings struct {
	mu   sync.Mutex
	held map[sought]sighting
}

// What a lookup was made for: the program as the provider names it and with the profile's variables read into it, the profile's home
// folder, and this process's search path with its extensions of programs
type sought struct {
	command, named, home, path, extensions string
}

// What one lookup found, the program's path and whether there is one, and when it was made
type sighting struct {
	at    time.Time
	found string
	ok    bool
}

// Program of the name as a launch finds it, provider.Locate with the profile's environment, false when there is none. A lookup of the
// same name made less than seenFor ago for the same environment and search path answers again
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

// Registers the transport, with what tells whether a provider of the kind is ready and which models its program offers, and with the
// server, which closes it as icebath goes so no program it started is left running
func Register(registry *transport.Registry, creds *credentials.Registry, catalog *models.Registry, cfg *config.Config,
	providers *provider.Registry, stores *sessions.Registry, toolset *tools.Registry, served *server.Registry) {
	r := &registrant{config: cfg, providers: providers, sessions: stores, tools: toolset, start: start}
	registry.Register(r)
	creds.Register(r)
	catalog.Register(r)
	served.Register(r)
}

// Serves nothing: the transport is registered with the server to be closed with it
func (r *registrant) Mount(*connect.Server) {}

func (r *registrant) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{
		provider.ModeACP: func(route provider.Route) (provider.Client, error) { return &client{r: r, route: route}, nil },
	}
}

// The provider a route is of, as the settings have it now: the provider of the profile by its name, otherwise the kind itself as a provider
// nobody added, which a route to a kind by name is of, otherwise the route alone when it names its own program
func (r *registrant) instance(cfg *config.Config, route provider.Route) (provider.Instance, error) {
	if instance, ok := r.providers.Instance(cfg, route.Provider); ok {
		return instance, nil
	}
	if spec, ok := r.providers.Spec(cmp.Or(route.Spec, route.Provider)); ok && spec.Mode == provider.ModeACP {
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
		Message: "The profile has no provider named " + route.Provider + " any more. Pick another model with /model."}
}

// The provider of an account is ready when its program is on this computer, whichever account it is: the program keeps the sign-in,
// which only a request shows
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

// Why a provider of the kind is not ready: its arguments can't be read, it names no program, or its program is not on this computer.
// Nothing to say of one whose program is there
func (r *registrant) Why(account credentials.Account) (string, bool) {
	if account.Provider.Spec.Mode != provider.ModeACP {
		return "", false
	}
	command, _, err := account.Provider.Launch(account.Provider.Settings.LookupEnv)
	switch {
	case err != nil:
		return err.Error(), true
	case command == "":
		return "It names no program to run. Set Command in the settings of the provider in /providers.", true
	}
	if _, ok := r.look(command, account.Provider.Settings.LookupEnv); ok {
		return "", false
	}
	return "There is no program named " + command + " on this computer. " + missing(account.Provider), true
}

// No kind of its own: the catalog asks it of every route, and List answers each one that runs a program over the protocol
func (r *registrant) Kinds() []string { return nil }

// List returns the models the program of the route's provider offers the account it is signed in with, asked of a session made for the
// question: each with the name the program shows, the program's own order and the one a session starts with as the default.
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
	s, err := r.open(asking, cfg, route, instance, dir, false, nil)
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

// The folder the session of a request works in, which is where the program runs: the home folder for a request of no session
func (r *registrant) folder(ctx context.Context, cfg *config.Config, session string) string {
	if session != "" && r.sessions != nil {
		if store, err := r.sessions.Of(cfg); err == nil {
			if kept, err := store.Get(ctx, session); err == nil {
				if info, err := os.Stat(kept.GetDirectory()); err == nil && info.IsDir() {
					return kept.GetDirectory()
				}
			}
		}
	}
	dir, _ := os.UserHomeDir()
	return dir
}

// Has the program answer the request: one prompt that carries everything said so far and the tools on offer, answered with text, which
// is told on as it is written, and with the calls of tools the program wrote into it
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
	s, err := c.r.open(ctx, cfg, c.route, instance, c.r.folder(ctx, cfg, request.SessionID), true, fn)
	if err != nil {
		return nil, err
	}
	defer s.close()
	// A model that is the name of the kind itself, as a route with no model of its own is given, leaves the choice to the program
	if model := strings.TrimSpace(strings.TrimPrefix(c.route.Model, c.route.Provider+"/")); model != "" && model != instance.Spec.Name {
		s.pick(ctx, model)
	}
	var ended acp.PromptResponse
	err = s.call(ctx, acp.MethodSessionPrompt, acp.PromptRequest{SessionID: s.state.SessionID, Prompt: []acp.ContentBlock{acp.TextBlock(asked)}},
		&ended)
	// What the program tells once its answer is in is no part of the reply
	s.mu.Lock()
	defer s.mu.Unlock()
	s.over = true
	if err != nil {
		// A request given up is told to the program before it is ended, so it stops what it does for it
		if ctx.Err() != nil {
			s.conn.Notify(acp.MethodSessionCancel, acp.SessionNamed{SessionID: s.state.SessionID})
		}
		return nil, err
	}
	written, thought := s.text.String(), s.thought.String()
	calls, text := extract(written)
	// What was held back while it could have been the start of a call, and was none, is told on now
	if len(calls) == 0 && s.told < len(written) && fn != nil {
		fn(provider.StreamEvent{Kind: provider.EventTextDelta, Text: written[s.told:]})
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

// What a reply used as a program counts it. The tokens read from and written to its cache are among its input too, and taken out of it,
// unless its total counts them apart from the input, as the protocol has it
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
