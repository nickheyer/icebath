package transport

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Polling cadence for guidance/silence, sibling tool-call batching window, and lifecycle timeouts.
const (
	tick       = 250 * time.Millisecond
	siblings   = 150 * time.Millisecond
	startWait  = 2 * time.Minute
	stopWait   = 10 * time.Second
	compactMax = 15 * time.Minute
	// Maximum buffered bytes per active step for extracting the latest progress line.
	progressHeld = 64 << 10
)

// Supported reasoning effort names in baseline and newer Codex releases.
var (
	efforts = []string{"none", "minimal", "low", "medium", "high", "xhigh"}
	higher  = []string{"max", "ultra", "persistent"}
)

// tiers returns the Codex service tier a requested tier maps to, or an empty string for a tier Codex does not accept.
func tiers(asked string) string {
	switch asked {
	case "priority":
		return "fast"
	case "flex":
		return "flex"
	}
	return ""
}

// Phase name marking intermediate commentary messages.
const phaseCommentary = "commentary"

// Pattern matching characters disallowed in Codex tool names, compiled on first use.
var toolName = lazyRegexp(`[^a-zA-Z0-9_-]`)

// serving marks the thread active and returns a cleanup callback that records completion time and wakes the idle reaper.
func (t *thread) serving() func() {
	t.mu.Lock()
	t.streaming = true
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		t.streaming, t.used = false, time.Now()
		t.mu.Unlock()
		t.c.poke()
	}
}

// stream executes one turn (or resumes a turn waiting on dynamic icebath tool results) on the session's Codex app server.
func (t *thread) stream(ctx context.Context, cfg *config.Config, route provider.Route, request *provider.Request, fn provider.StreamFunc) (
	*provider.Response, error) {
	t.running.Lock()
	defer t.running.Unlock()
	defer t.serving()()
	how, err := t.c.reaching(cfg, route)
	if err != nil {
		return nil, own(route, provider.ErrInvalidRequest, err.Error())
	}
	model := request.Model
	var efforts []string
	if t.c.listing != nil && t.c.listing.Host() != nil {
		asked := route
		asked.Model = model
		efforts = t.c.listing.Host().Facts(ctx, cfg, asked).EffortsFor(provider.FieldReasoningObjectEffort)
	}
	folder := request.Session.Folder
	said := instructions(request.Messages)
	// Skip restarting the thread while an in-flight turn is waiting on dynamic tool results.
	t.mu.Lock()
	waiting := t.loaded && t.turn != ""
	t.mu.Unlock()
	var o opening
	if !waiting {
		o = t.opening(ctx, cfg, how, model, folder, said, request.Tools)
		t.mu.Lock()
		stale := t.loaded && t.shape != o.shape && t.turn == ""
		t.mu.Unlock()
		if stale {
			t.retire("Restarting session Codex thread because configuration changed.")
		}
	}
	prog, err := t.ready(ctx, cfg, route, folder, how)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	t.route, t.cfg, t.host = route, cfg, request.Session
	gone := !(t.loaded && t.id != "") && o.shape == ""
	t.mu.Unlock()
	if gone {
		// Rebuild opening config if the app server exited while waiting for tool results.
		o = t.opening(ctx, cfg, how, model, folder, said, request.Tools)
	}
	run := &pass{t: t, prog: prog, cfg: cfg, route: route, request: request, fn: fn, model: model, names: o.names, started: map[string]*sessionsv1.ToolCall{},
		output: map[string]*progressed{}, efforts: efforts}
	// Emit any rate limits received before the pass, and again when the pass finishes.
	run.limited()
	defer run.limited()
	if err := run.open(ctx, o); err != nil {
		return nil, err
	}
	return run.run(ctx)
}

// offer converts session tools into Codex DynamicTool definitions, excluding built-in overlaps and delegated MCP server tools.
func (c *Codex) offer(cfg *config.Config, definitions []map[string]any, withheld map[string]bool) ([]appserver.DynamicTool, map[string]string) {
	which := cfg.GetString(codexappconfig.Tools)
	names := map[string]string{}
	if which == codexappconfig.None {
		return nil, names
	}
	off := cfg.GetString(codexappconfig.Servers) == codexappconfig.ServersOff
	var offered []appserver.DynamicTool
	unsafe := toolName()
	for _, definition := range definitions {
		function, _ := definition["function"].(map[string]any)
		name, _ := function["name"].(string)
		if name == "" || which == codexappconfig.Beside && c.ownWork(name) || c.serverTool(name, withheld, off) {
			continue
		}
		description, _ := function["description"].(string)
		schema, _ := function["parameters"].(map[string]any)
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		// Enforce the 64-character tool name limit and disambiguate collisions with numeric suffixes.
		safe := strs.Head(unsafe.ReplaceAllString(name, "_"), 64)
		for taken := 2; names[safe] != ""; taken++ {
			safe = strs.Head(unsafe.ReplaceAllString(name, "_"), 60) + fmt.Sprintf("_%d", taken)
		}
		names[safe] = name
		offered = append(offered, appserver.DynamicTool{Name: safe, Description: cmp.Or(description, name), InputSchema: schema})
	}
	return offered, names
}

// commandsOffered reports whether any offered tool definition executes shell commands.
func (c *Codex) commandsOffered(definitions []map[string]any) bool {
	for _, definition := range definitions {
		function, _ := definition["function"].(map[string]any)
		name, _ := function["name"].(string)
		if def, ok := c.tools.Def(name); ok && def.Runs == tools.RunsCommands {
			return true
		}
	}
	return false
}

// ownWork reports whether a tool duplicates Codex's built-in shell or filesystem tools.
func (c *Codex) ownWork(name string) bool {
	def, ok := c.tools.Def(name)
	return ok && (def.Paths != nil || def.Icon == tools.IconShell || def.Icon == tools.IconOutput)
}

// serverTool reports whether a tool belongs to a withheld or disabled MCP server.
func (c *Codex) serverTool(name string, withheld map[string]bool, off bool) bool {
	def, ok := c.tools.Def(name)
	return ok && def.MCP != "" && (off || withheld[def.MCP])
}

// progressed buffers streaming output for a running tool call and rate-limits progress events.
type progressed struct {
	text strings.Builder
	told time.Time
}

// pass tracks state for a single turn or compaction pass on a Codex app server.
type pass struct {
	t       *thread
	prog    *appserver.Program
	cfg     *config.Config
	route   provider.Route
	request *provider.Request
	fn      provider.StreamFunc
	model   string
	// Supported reasoning effort values for the active model, or nil if unknown.
	efforts []string
	// Maps exposed dynamic tool names back to original icebath tool names.
	names map[string]string
	// Active turn identifier.
	turn string
	// Latest assistant message text buffered until we know whether another step follows.
	held string
	// Pending reasoning blocks attached to the next assistant message.
	thought []string
	// In-progress built-in tool calls and their buffered output, keyed by item ID.
	started map[string]*sessionsv1.ToolCall
	output  map[string]*progressed
	// Count of plan updates emitted during this turn.
	plans int
	// Dynamic icebath tool calls returned to the agent loop.
	calls []*waiting
	// Steering messages queued until the active turn ends.
	later []string
	// Actual serving model after rerouting and any turn error.
	served  string
	failure *appserver.TurnError
	// When the last event arrived, for silence detection.
	heard time.Time
	// True when running thread/compact rather than a user turn.
	compacting bool
	// True if Codex automatically compacted the thread during this pass.
	shortened bool
}

// emit forwards a stream event to the agent, redacting secrets from stored assistant steps.
func (p *pass) emit(event provider.StreamEvent) error {
	if p.fn == nil {
		return nil
	}
	if m := event.Message; event.Kind == provider.EventStep && m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
		m.Text, m.Reasoning = terminal.RedactReply(p.cfg, m.GetText()), terminal.RedactReply(p.cfg, m.GetReasoning())
		for i, said := range m.GetCommentary() {
			m.Commentary[i] = terminal.RedactReply(p.cfg, said)
		}
	}
	return p.fn(event)
}

// say emits a status notification line to the stream consumer.
func (p *pass) say(text string) {
	p.emit(provider.StreamEvent{Kind: provider.EventStatus, Text: text})
}

// open ensures the session's Codex thread is loaded, resuming any compatible stored thread or starting a fresh one.
// If Codex rejects or fails to start delegated MCP servers, they are reclaimed by icebath and the thread reopens with their tools.
func (p *pass) open(ctx context.Context, o opening) error {
	t := p.t
	t.mu.Lock()
	loaded := t.loaded && t.id != ""
	if loaded {
		p.names = t.names
	}
	t.mu.Unlock()
	if loaded {
		return nil
	}
	home := cmp.Or(strings.TrimSpace(p.prog.Hello.CodexHome), t.c.folder(p.cfg))
	held := t.c.kept(ctx, p.cfg, t.session)
	starting, cancel := context.WithTimeout(ctx, startWait)
	defer cancel()
	plugins := p.plugins(starting)
	// Retry once if Codex rejects delegated MCP server settings, and track whether the user was already notified.
	retried, told := false, false
	for {
		id, model, fresh := held.ID, "", false
		if held.ID != "" && held.Folder == home && held.Tools == o.mark {
			var err error
			model, err = p.resume(starting, o, held.ID, plugins)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				// The crash stopped the app server, so a fresh thread on it cannot start either.
				if _, crashed := errors.AsType[*transport.CrashError](err); crashed {
					return p.refused("resume session thread", err)
				}
				if p.fallback(&o, &retried, err) {
					told = true
					continue
				}
				if p.unplug(&plugins, err) {
					continue
				}
				log.Warn().Str("session", t.session).Str("thread", held.ID).AnErr("refusal", err).Msg("Failed to resume Codex session thread")
				p.say("Codex could not resume this session's thread; starting a fresh thread with prior conversation context.")
				held = Bound{}
				continue
			}
		} else {
			if held.ID != "" && !told {
				p.say("Session tools or Codex directory changed; starting a fresh thread with prior conversation context.")
				told = true
			}
			var err error
			id, model, err = p.start(starting, o, plugins)
			if err != nil {
				if p.fallback(&o, &retried, err) {
					told = true
					continue
				}
				if p.unplug(&plugins, err) {
					continue
				}
				return p.refused("start thread", err)
			}
			if id == "" {
				return own(p.route, provider.ErrServer, "Codex started a thread without returning an ID. Please retry your message.")
			}
			fresh = true
		}
		if missing := p.unstarted(starting, o); len(missing) > 0 {
			mark := o.mark
			o = t.takeBack(p.cfg, o, missing)
			p.unlisted(slices.Sorted(maps.Keys(missing)), o.mark != mark)
			if fresh {
				// Clean up the newly created empty thread before reopening with reclaimed server tools.
				if err := forgetThread(starting, p.prog, home, id); err != nil {
					log.Debug().Str("session", t.session).Str("thread", id).Err(err).Msg("Failed to delete superseded Codex thread")
				}
			}
			told = true
			continue
		}
		handed := map[string]string{}
		for name, server := range o.handed {
			handed[server.codex] = name
		}
		t.mu.Lock()
		t.id, t.loaded, t.shape, t.model, t.names, t.handed = id, true, o.shape, model, o.names, handed
		if fresh {
			t.tier, t.tiers = "", false
		}
		t.mu.Unlock()
		p.names = o.names
		if fresh {
			t.c.keep(ctx, p.cfg, t.session, Bound{ID: id, Folder: home, Tools: o.mark})
		}
		p.name(ctx)
		return nil
	}
}

// resume attaches to an existing Codex thread with updated config and returns its model ID.
func (p *pass) resume(ctx context.Context, o opening, id string, plugins map[string]any) (string, error) {
	resume := o.params
	resume.Config = withPlugins(o.params.Config, plugins)
	resume.ThreadID, resume.DeveloperInstructions = id, o.said
	var answered appserver.ThreadResponse
	if err := p.prog.Call(ctx, appserver.MethodThreadResume, resume, &answered); err != nil {
		return "", err
	}
	if answered.ID() != id {
		return "", fmt.Errorf("Codex resumed thread %q instead of expected %q.", answered.ID(), id)
	}
	return answered.Model, nil
}

// start creates a new Codex thread seeded with prior session history and returns its thread and model IDs.
func (p *pass) start(ctx context.Context, o opening, plugins map[string]any) (string, string, error) {
	start := o.params
	start.Config = withPlugins(o.params.Config, plugins)
	start.DynamicTools = o.offered
	start.DeveloperInstructions = strings.TrimSpace(o.said + "\n\n" + seed(p.request.Messages))
	var answered appserver.ThreadResponse
	if err := p.prog.Call(ctx, appserver.MethodThreadStart, start, &answered); err != nil {
		return "", "", err
	}
	return answered.ID(), answered.Model, nil
}

// fallback reclaims delegated MCP servers once when Codex rejects thread configuration due to their settings.
func (p *pass) fallback(o *opening, retried *bool, err error) bool {
	refusal, ok := settingsRefused(err)
	if !ok || *retried || len(o.handed) == 0 {
		return false
	}
	*retried = true
	names := slices.Sorted(maps.Keys(o.handed))
	log.Warn().Str("session", p.t.session).Strs("servers", names).Str("refusal", refusal.Message).
		Msg("Codex rejected delegated MCP servers; falling back to icebath")
	back := map[string]string{}
	for _, name := range names {
		back[name] = quoted(p.cfg, "Codex rejected delegated configuration: "+strs.Full(refusal.Message))
	}
	*o = p.t.takeBack(p.cfg, *o, back)
	p.say("Codex rejected delegated MCP servers (" + strings.TrimRight(strings.TrimSpace(refusal.Message), ".") +
		"); icebath will manage them for this session.")
	return true
}

// unplug drops plugin disable overrides when Codex rejects them, preserving Codex defaults for the process lifetime.
func (p *pass) unplug(plugins *map[string]any, err error) bool {
	refusal, ok := settingsRefused(err)
	if !ok || len(*plugins) == 0 {
		return false
	}
	t := p.t
	log.Warn().Str("session", t.session).Strs("plugins", slices.Sorted(maps.Keys(*plugins))).Str("refusal", refusal.Message).
		Msg("Codex rejected plugin disable overrides; keeping Codex plugin defaults")
	p.say("Codex rejected overrides disabling unavailable plugins (" + strings.TrimRight(strings.TrimSpace(refusal.Message), ".") +
		"); keeping Codex plugin defaults.")
	*plugins = nil
	t.mu.Lock()
	if t.pluginsGen == t.gen {
		t.plugins = map[string]bool{}
	}
	t.mu.Unlock()
	return true
}

// unlisted logs and notifies the user that Codex failed to start specific delegated MCP servers.
func (p *pass) unlisted(names []string, offered bool) {
	log.Warn().Str("session", p.t.session).Strs("servers", names).Msg("Codex failed to start delegated MCP servers; falling back to icebath")
	which, them, their := "MCP server "+names[0], "it", "its"
	if len(names) > 1 {
		which, them, their = "MCP servers "+strs.And(names), "them", "their"
	}
	if offered {
		p.say("Codex did not start delegated " + which + "; icebath will manage " + them + " and restart the thread with " + their + " tools.")
		return
	}
	p.say("Codex did not start delegated " + which + "; icebath will manage " + them + " for this session.")
}

// unstarted checks mcpServerStatus/list once per app server and server config hash, returning delegated servers that failed to start.
func (p *pass) unstarted(ctx context.Context, o opening) map[string]string {
	if len(o.handed) == 0 {
		return nil
	}
	t := p.t
	t.mu.Lock()
	gen, looked := t.gen, t.serversGen == t.gen
	for name, server := range o.handed {
		if t.serversLooked[name] != server.mark {
			looked = false
		}
	}
	t.mu.Unlock()
	if looked {
		return nil
	}
	listed, err := p.listedServers(ctx)
	if err != nil {
		log.Debug().Str("session", t.session).Err(err).Msg("Failed to list Codex MCP servers; keeping delegated servers")
	}
	if err == nil || ctx.Err() == nil {
		t.mu.Lock()
		if t.gen == gen {
			if t.serversGen != gen || t.serversLooked == nil {
				t.serversLooked = map[string]string{}
			}
			t.serversGen = gen
			for name, server := range o.handed {
				t.serversLooked[name] = server.mark
			}
		}
		t.mu.Unlock()
	}
	if err != nil {
		return nil
	}
	missing := map[string]string{}
	for name, server := range o.handed {
		failure, ok := listed[server.codex]
		switch {
		case !ok:
			missing[name] = "Codex failed to start this server."
		case failure != "":
			missing[name] = quoted(p.cfg, "Codex failed to start this server: "+strs.Full(failure))
		}
	}
	return missing
}

// listedServers collects MCP server statuses across up to 20 pages, mapping Codex server names to any failure messages.
func (p *pass) listedServers(ctx context.Context) (map[string]string, error) {
	asking, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	listed := map[string]string{}
	cursor := ""
	for range 20 {
		var servers appserver.MCPServerList
		if err := p.prog.Call(asking, appserver.MethodMCPServerStatus, appserver.ListParams{Cursor: cursor}, &servers); err != nil {
			return nil, err
		}
		for _, server := range servers.Data {
			listed[server.Name] = strings.TrimSpace(server.Failure)
		}
		if servers.NextCursor == nil || *servers.NextCursor == "" {
			return listed, nil
		}
		cursor = *servers.NextCursor
	}
	return nil, errors.New("Codex MCP server listing exceeded 20 pages.")
}

// plugins returns thread config overrides disabling installed plugins that Codex marks unavailable.
func (p *pass) plugins(ctx context.Context) map[string]any {
	t := p.t
	t.mu.Lock()
	gen, known := t.gen, t.plugins
	read := t.pluginsGen == gen
	t.mu.Unlock()
	if !read {
		listed, ok := p.programPlugins(ctx)
		known = listed
		if ok {
			t.mu.Lock()
			if t.gen == gen {
				t.plugins, t.pluginsGen = listed, gen
			}
			t.mu.Unlock()
		}
	}
	off := map[string]any{}
	for id, usable := range known {
		// Dotted plugin IDs cannot be addressed in dotted thread config keys.
		if !usable && !strings.Contains(id, ".") {
			off["plugins."+id+".enabled"] = false
		}
	}
	return off
}

// programPlugins queries plugin/list once per app server generation and caches each enabled plugin's usability.
func (p *pass) programPlugins(ctx context.Context) (map[string]bool, bool) {
	asking, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	known := map[string]bool{}
	var list appserver.PluginList
	if err := p.prog.Call(asking, appserver.MethodPluginList, map[string]any{}, &list); err != nil {
		log.Debug().Str("session", p.t.session).Err(err).Msg("Failed to list Codex plugins; keeping default plugin state")
		return known, ctx.Err() == nil
	}
	for _, plugin := range listedPlugins(p.cfg, list) {
		if !plugin.Enabled {
			continue
		}
		known[plugin.ID()] = plugin.Usable()
		if !plugin.Usable() && strings.Contains(plugin.ID(), ".") {
			log.Warn().Str("session", p.t.session).Str("plugin", plugin.ID()).Str("availability", plugin.Available).
				Msg("Unavailable Codex plugin ID contains a dot and cannot be disabled via thread settings")
		}
	}
	return known, true
}

// limited emits any unforwarded Codex rate-limit snapshot to the stream consumer.
func (p *pass) limited() {
	if p.fn == nil {
		return
	}
	t := p.t
	t.mu.Lock()
	snapshot, at, told := t.limits, t.limitsAt, t.limitsTold
	t.limitsTold = true
	t.mu.Unlock()
	if snapshot == nil || told {
		return
	}
	if limits := limitsOf(snapshot, p.route.Provider, at); limits != nil {
		p.emit(provider.StreamEvent{Kind: provider.EventOpened, Limits: limits})
	}
}

// name sets the Codex thread display name from the icebath session title.
func (p *pass) name(ctx context.Context) {
	title := p.t.c.title(ctx, p.cfg, p.t.session)
	if title == "" {
		return
	}
	asking, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	if err := p.prog.Call(asking, appserver.MethodThreadName, appserver.ThreadNameParams{ThreadID: p.t.id, Name: "icebath: " + title}, nil); err != nil {
		log.Debug().Str("session", p.t.session).Err(err).Msg("Failed to set Codex thread title")
	}
}

// run resumes a waiting dynamic tool-call turn if tool results match, or starts a new turn.
func (p *pass) run(ctx context.Context) (*provider.Response, error) {
	t := p.t
	t.mu.Lock()
	waits, turn := t.waits, t.turn
	t.waits = nil
	t.mu.Unlock()
	texts, media := input(p.request.Messages)
	if turn != "" && len(waits) > 0 {
		p.turn = turn
		ran := results(p.request.Messages)
		all := true
		for _, w := range waits {
			if result, ok := ran[w.call.GetId()]; ok {
				w.answer <- answerOf(result)
			} else {
				all = false
				w.answer <- notRun("Agent diverged and did not execute this tool call.")
			}
		}
		if all {
			if len(texts) > 0 {
				p.steer(ctx, texts)
			}
			return p.drive(ctx)
		}
		// Abort the waiting turn before starting a replacement turn when the agent skipped tool calls.
		p.stop()
	} else if turn != "" {
		p.turn = turn
		p.stop()
	}
	if p.cfg.GetString(codexappconfig.Compaction) == codexappconfig.Early && t.nearlyFull(p.cfg) {
		p.say("Compacting session first because it is near the model context limit.")
		if _, err := p.compact(ctx); err != nil {
			p.say("Failed to compact session: " + strs.Full(err.Error()))
		}
	}
	if len(texts) == 0 && len(media) == 0 {
		texts = []string{"Continue from where you left off."}
	}
	if err := p.begin(ctx, texts, media); err != nil {
		return nil, err
	}
	return p.drive(ctx)
}

// answerOf converts a session tool result message into a Codex ToolCallAnswer.
func answerOf(result *sessionsv1.Message) appserver.ToolCallAnswer {
	answer := appserver.ToolCallAnswer{Success: !result.GetFailed()}
	if text := result.GetText(); text != "" || len(result.GetMedia()) == 0 {
		answer.ContentItems = append(answer.ContentItems, appserver.ContentItem{Type: appserver.ContentText, Text: text})
	}
	for _, picture := range result.GetMedia() {
		if strings.HasPrefix(picture.GetMimeType(), "image/") {
			answer.ContentItems = append(answer.ContentItems, appserver.ContentItem{Type: appserver.ContentImage,
				ImageURL: "data:" + picture.GetMimeType() + ";base64," + base64.StdEncoding.EncodeToString(picture.GetData())})
		}
	}
	return answer
}

// nearlyFull reports whether the last request's input tokens reached the configured compaction threshold.
func (t *thread) nearlyFull(cfg *config.Config) bool {
	share := cast.ToFloat64(cfg.Get(contextsconfig.Threshold))
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.window > 0 && t.lastInput > 0 && float64(t.lastInput)/float64(t.window) >= share
}

// begin starts a new Codex turn with the prompt text, images, model, effort, and service tier.
func (p *pass) begin(ctx context.Context, texts []string, media []*sessionsv1.Media) error {
	t := p.t
	inputs := []appserver.Input{appserver.TextInput(strings.Join(texts, "\n\n"))}
	for _, picture := range media {
		if strings.HasPrefix(picture.GetMimeType(), "image/") {
			inputs = append(inputs, appserver.Input{Type: appserver.InputImage,
				URL: "data:" + picture.GetMimeType() + ";base64," + base64.StdEncoding.EncodeToString(picture.GetData())})
		}
	}
	params := appserver.TurnStartParams{ThreadID: t.id, Input: inputs, Model: p.model, Summary: p.cfg.GetString(codexappconfig.Summary)}
	asked, _ := p.request.Extra["service_tier"].(string)
	tier := tiers(strings.ToLower(strings.TrimSpace(asked)))
	t.mu.Lock()
	changed := !t.tiers || t.tier != tier
	t.turn, t.opened = "starting", time.Now()
	version := t.version
	t.mu.Unlock()
	switch effort := strings.ToLower(strings.TrimSpace(p.request.Reasoning.Effort)); {
	case slices.Contains(efforts, effort):
		params.Effort = effort
	case slices.Contains(higher, effort) && version.Before(appserver.Efforts):
		params.Effort = "xhigh"
	case slices.Contains(higher, effort):
		params.Effort = effort
	}
	if params.Effort != "" && len(p.efforts) > 0 {
		params.Effort = provider.ClampEffort(params.Effort, p.efforts, nil)
	}
	if changed {
		value := json.RawMessage("null")
		if tier != "" {
			value, _ = json.Marshal(tier)
		}
		params.ServiceTier = &value
	}
	var answered appserver.TurnResponse
	if err := p.prog.Call(ctx, appserver.MethodTurnStart, params, &answered); err != nil {
		t.mu.Lock()
		t.turn = ""
		t.mu.Unlock()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return p.refused("start turn", err)
	}
	p.turn = answered.Turn.ID
	t.mu.Lock()
	t.turn, t.tier, t.tiers = cmp.Or(p.turn, "starting"), tier, true
	t.mu.Unlock()
	p.heard = time.Now()
	return nil
}

// steer injects user guidance into the active turn, or queues it for a follow-up turn if rejected or not yet started.
func (p *pass) steer(ctx context.Context, texts []string) {
	if p.turn == "" || p.turn == "starting" {
		p.later = append(p.later, texts...)
		return
	}
	asking, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	var answered appserver.TurnSteerResponse
	err := p.prog.Call(asking, appserver.MethodTurnSteer, appserver.TurnSteerParams{ThreadID: p.t.id, Input: []appserver.Input{
		appserver.TextInput(strings.Join(texts, "\n\n"))}, Expected: p.turn}, &answered)
	if err != nil {
		log.Debug().Str("session", p.t.session).Err(err).Msg("Codex rejected mid-turn steering; queuing guidance as next turn")
		p.later = append(p.later, texts...)
		return
	}
	p.emit(provider.StreamEvent{Kind: provider.EventActivity, Text: "Guidance applied to active turn"})
}

// drive consumes app server notifications until the turn completes, requests dynamic tools, times out, or fails.
func (p *pass) drive(ctx context.Context) (*provider.Response, error) {
	t := p.t
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	silence := p.cfg.GetDuration(codexappconfig.Silence)
	t.mu.Lock()
	box := t.inbox
	t.mu.Unlock()
	p.heard = time.Now()
	for {
		select {
		case <-ctx.Done():
			p.stop()
			p.flush()
			p.settle("interrupted")
			return nil, ctx.Err()
		case <-p.prog.Done():
			failure := p.ended()
			p.flush()
			p.settle("failed")
			t.retire("")
			return nil, failure
		case <-box.ready:
			for {
				item, ok := box.take()
				if !ok {
					break
				}
				p.heard = time.Now()
				if item.call != nil {
					p.calls = append(p.calls, item.call)
					continue
				}
				over, err := p.note(item.method, item.params)
				if err != nil {
					// Stop the turn if persisting or emitting its progress fails.
					p.stop()
					p.settle("failed")
					return nil, err
				}
				if !over {
					continue
				}
				if len(p.later) > 0 && !p.compacting {
					texts := p.later
					p.later = nil
					p.flush()
					if err := p.begin(ctx, texts, nil); err != nil {
						p.settle("failed")
						return nil, err
					}
					continue
				}
				return p.finish()
			}
			if len(p.calls) > 0 {
				return p.handOver(ctx, box)
			}
		case <-ticker.C:
			if !p.compacting {
				p.guide(ctx)
			}
			t.mu.Lock()
			asking := len(t.asking) > 0
			t.mu.Unlock()
			if asking {
				p.heard = time.Now()
			} else if silence > 0 && time.Since(p.heard) > silence {
				p.stop()
				p.flush()
				p.settle("failed")
				return nil, own(p.route, provider.ErrNetwork, fmt.Sprintf("Codex produced zero output for %s, so the turn was stopped. Change the response timeout with /settings codex_app.silence.",
					strs.Span(silence)))
			}
		}
	}
}

// handOver batches near-simultaneous dynamic tool calls and returns them to the agent loop.
func (p *pass) handOver(ctx context.Context, box *inbox) (*provider.Response, error) {
	// Wait briefly for sibling tool calls dispatched in the same batch.
	timer := time.NewTimer(siblings)
	defer timer.Stop()
	for waiting := true; waiting; {
		select {
		case <-ctx.Done():
			p.stop()
			p.flush()
			p.settle("interrupted")
			return nil, ctx.Err()
		case <-p.prog.Done():
			failure := p.ended()
			p.flush()
			p.settle("failed")
			p.t.retire("")
			return nil, failure
		case <-box.ready:
			for {
				item, ok := box.take()
				if !ok {
					break
				}
				if item.call != nil {
					p.calls = append(p.calls, item.call)
					continue
				}
				over, err := p.note(item.method, item.params)
				if err != nil {
					log.Debug().Str("session", p.t.session).Err(err).Msg("Codex failed while calling icebath tools")
					p.stop()
					p.settle("failed")
					return nil, err
				}
				if over {
					return p.finish()
				}
			}
		case <-timer.C:
			waiting = false
		}
	}
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: p.held, Reasoning: p.reasoning()}
	p.held = ""
	for _, w := range p.calls {
		call := &sessionsv1.ToolCall{Id: w.call.GetId(), Name: cmp.Or(p.names[w.call.GetName()], w.call.GetName()), Arguments: w.call.GetArguments()}
		w.call = call
		message.ToolCalls = append(message.ToolCalls, call)
	}
	p.t.mu.Lock()
	p.t.used = time.Now()
	p.t.mu.Unlock()
	p.t.c.told(Event{Kind: Turned, Profile: p.t.profile, Outcome: "tools"})
	return &provider.Response{Message: message, FinishReason: "tool_calls", Usage: p.usage(), Model: p.served, Compacted: p.shortened}, nil
}

// finish returns the final assistant response or error after turn completion.
func (p *pass) finish() (*provider.Response, error) {
	if p.failure != nil {
		failure := p.failed(p.failure)
		p.flush()
		p.settle("failed")
		return nil, failure
	}
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: p.held, Reasoning: p.reasoning()}
	p.held = ""
	p.settle("completed")
	return &provider.Response{Message: message, FinishReason: "stop", Usage: p.usage(), Model: p.served, Compacted: p.shortened}, nil
}

// settle clears active turn state, unblocks pending tool waits, and emits turn telemetry.
func (p *pass) settle(outcome string) {
	t := p.t
	t.mu.Lock()
	// Discard pending file change previews when the turn ends.
	t.turn, t.used, t.changes = "", time.Now(), nil
	opened := t.opened
	waits := t.waits
	t.waits = nil
	t.mu.Unlock()
	for _, w := range waits {
		close(w.answer)
	}
	if !p.compacting {
		event := Event{Kind: Turned, Profile: t.profile, Outcome: outcome}
		if !opened.IsZero() {
			event.Seconds = time.Since(opened).Seconds()
		}
		if p.failure != nil {
			event.Failure = p.failure.Message
		}
		t.c.told(event)
	}
}

// usage consumes unbilled token usage reported since the previous response, separating cached input from total input.
func (p *pass) usage() *provider.Usage {
	p.t.mu.Lock()
	spent := p.t.spent
	p.t.spent = appserver.Tokens{}
	p.t.mu.Unlock()
	if spent == (appserver.Tokens{}) {
		return nil
	}
	return &provider.Usage{Input: max(spent.Input-spent.Cached-spent.CacheWrite, 0), CacheRead: spent.Cached, CacheWrite: spent.CacheWrite,
		Output: spent.Output, Reasoning: spent.Reasoning}
}

// reasoning drains accumulated reasoning lines into a single string.
func (p *pass) reasoning() string {
	text := strings.TrimSpace(strings.Join(p.thought, "\n"))
	p.thought = nil
	return text
}

// flush emits any buffered assistant message as a session step.
func (p *pass) flush() {
	p.step(false)
}

// step emits buffered assistant text and reasoning as a step, flagging intermediate commentary messages.
func (p *pass) step(commentary bool) {
	if strings.TrimSpace(p.held) == "" && len(p.thought) == 0 {
		p.held = ""
		return
	}
	message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: p.held, Reasoning: p.reasoning()}
	if said := strings.TrimSpace(p.held); commentary && said != "" {
		message.Commentary = []string{said}
	}
	p.held = ""
	p.emit(provider.StreamEvent{Kind: provider.EventStep, Message: message})
}

// stop interrupts the active turn and waits briefly for Codex to confirm termination.
func (p *pass) stop() {
	if p.turn == "" {
		return
	}
	turn := p.turn
	asking, cancel := context.WithTimeout(context.Background(), stopWait)
	defer cancel()
	if turn != "starting" {
		if err := p.prog.Call(asking, appserver.MethodTurnInterrupt, appserver.TurnInterruptParams{ThreadID: p.t.id, TurnID: turn}, nil); err != nil {
			log.Debug().Str("session", p.t.session).Err(err).Msg("Failed to interrupt Codex turn")
		}
	}
	p.t.mu.Lock()
	box := p.t.inbox
	p.t.mu.Unlock()
	defer func() {
		// Unblock any pending dynamic tool calls on turn termination.
		p.turn = ""
		p.t.mu.Lock()
		waits := p.t.waits
		p.t.waits = nil
		p.t.mu.Unlock()
		for _, w := range waits {
			close(w.answer)
		}
	}()
	for {
		select {
		case <-asking.Done():
			return
		case <-p.prog.Done():
			return
		case <-box.ready:
			for {
				item, ok := box.take()
				if !ok {
					break
				}
				if item.call != nil {
					continue
				}
				if over, _ := p.note(item.method, item.params); over {
					p.failure = nil
					return
				}
			}
		}
	}
}

// guide polls for queued user guidance and injects it into the active turn.
func (p *pass) guide(ctx context.Context) {
	host := p.request.Session
	if host == nil || host.Guidance == nil || p.turn == "" || p.turn == "starting" {
		return
	}
	texts, err := host.Guidance(ctx)
	if err != nil {
		log.Warn().Str("session", p.t.session).Err(err).Msg("Failed to read queued user guidance for session")
	}
	if len(texts) > 0 {
		p.steer(ctx, texts)
	}
}

// note processes one app server notification and reports whether the active turn ended.
func (p *pass) note(method string, params json.RawMessage) (bool, error) {
	var scope appserver.Scope
	json.Unmarshal(params, &scope)
	if scope.ThreadID != "" && scope.ThreadID != p.t.id {
		return false, nil
	}
	if turn := scope.Turned(); turn != "" && p.turn != "" && p.turn != "starting" && turn != p.turn {
		return false, nil
	}
	switch method {
	case appserver.NoticeTurnStarted:
		if scope.Turn != nil && (p.turn == "" || p.turn == "starting") {
			p.turn = scope.Turn.ID
		}
	case appserver.NoticeAgentDelta, appserver.NoticePlanDelta:
		var delta appserver.Delta
		json.Unmarshal(params, &delta)
		if text := delta.Said(); text != "" {
			return false, p.emit(provider.StreamEvent{Kind: provider.EventTextDelta, Text: text})
		}
	case appserver.NoticeReasoningDelta, appserver.NoticeSummaryDelta, appserver.OlderReasoningDeltas[0], appserver.OlderReasoningDeltas[1]:
		var delta appserver.Delta
		json.Unmarshal(params, &delta)
		if text := delta.Said(); text != "" {
			return false, p.emit(provider.StreamEvent{Kind: provider.EventReasoningDelta, Text: text})
		}
	case appserver.NoticeSummaryPart:
		return false, p.emit(provider.StreamEvent{Kind: provider.EventReasoningDelta, Text: "\n\n"})
	case appserver.NoticeItemStarted:
		return false, p.begun(scope.Item)
	case appserver.NoticeItemCompleted:
		return false, p.completed(scope.Item)
	case appserver.NoticeCommandOutput, appserver.NoticeFileChangeDelta, appserver.NoticeMCPProgress:
		p.progress(params)
	case appserver.NoticePatchUpdated:
		var patched struct {
			ItemID  string             `json:"itemId"`
			Changes []appserver.Change `json:"changes"`
		}
		if json.Unmarshal(params, &patched) == nil {
			p.t.mu.Lock()
			if p.t.changes == nil {
				p.t.changes = map[string][]appserver.Change{}
			}
			p.t.changes[patched.ItemID] = patched.Changes
			p.t.mu.Unlock()
		}
	case appserver.NoticeTurnPlan:
		var plan appserver.Plan
		if json.Unmarshal(params, &plan) == nil {
			p.flush()
			p.plans++
			var history []*sessionsv1.Message
			if p.request != nil {
				history = p.request.Messages
			}
			p.t.mu.Lock()
			p.t.planned = planRevision(history, p.t.planned)
			revision := p.t.planned
			p.t.mu.Unlock()
			call, answer := planned(p.turn, p.plans, revision, plan)
			if err := p.emit(provider.StreamEvent{Kind: provider.EventStep, Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
				ToolCalls: []*sessionsv1.ToolCall{call}, Reasoning: p.reasoning()}}); err != nil {
				return false, err
			}
			return false, p.emit(provider.StreamEvent{Kind: provider.EventStep, Message: answer})
		}
	case appserver.NoticeTurnDiff:
		p.emit(provider.StreamEvent{Kind: provider.EventActivity, Text: "Codex modifying files"})
	case appserver.NoticeCompacted:
		p.compacted()
	case appserver.NoticeRateLimits:
		p.limited()
	case appserver.NoticeError:
		var notice appserver.ErrorNotice
		if json.Unmarshal(params, &notice) == nil {
			if notice.WillRetry {
				p.say("Codex encountered an error and is retrying: " + strs.Full(notice.Error.Message))
			} else {
				p.failure = &notice.Error
			}
		}
	case appserver.NoticeWarning, appserver.NoticeConfigWarning, appserver.NoticeDeprecation:
		var warning appserver.Warning
		if json.Unmarshal(params, &warning) == nil {
			p.warn(cmp.Or(warning.Summary, warning.Message), warning.Details)
		}
	case appserver.NoticeRerouted:
		var moved appserver.Rerouted
		if json.Unmarshal(params, &moved) == nil && moved.ToModel != "" {
			p.served = moved.ToModel
			text := "Codex switched to " + moved.ToModel
			if moved.FromModel != "" {
				text += " instead of " + moved.FromModel
			}
			if reason := strings.TrimSpace(moved.Reason); reason != "" {
				text += ": " + reason
			}
			p.say(strs.Full(text))
		}
	case appserver.NoticeTurnCompleted:
		if scope.Turn == nil {
			return true, nil
		}
		switch scope.Turn.Status {
		case appserver.TurnFailed:
			if scope.Turn.Error != nil {
				p.failure = scope.Turn.Error
			} else if p.failure == nil {
				p.failure = &appserver.TurnError{Message: "Codex reported a turn failure without details."}
			}
		case appserver.TurnInterrupted:
			if p.failure == nil && !p.compacting {
				p.say("Codex stopped the turn before completion.")
			}
		}
		return true, nil
	}
	return false, nil
}

// warn displays each distinct Codex warning at most once per app server instance.
func (p *pass) warn(text, details string) {
	text = strings.TrimSpace(text)
	if text == "" {
		return
	}
	t := p.t
	t.mu.Lock()
	if t.warned == nil {
		t.warned = map[string]bool{}
	}
	seen := t.warned[text]
	t.warned[text] = true
	t.mu.Unlock()
	if seen {
		return
	}
	line := "Codex warning: " + strs.Full(text)
	if details = strings.TrimSpace(details); details != "" {
		line += " " + strs.Full(details)
	}
	p.say(line)
}

// compacted records automatic thread compaction and notifies the user outside explicit compaction passes.
func (p *pass) compacted() {
	p.t.mu.Lock()
	p.t.compactions++
	p.t.mu.Unlock()
	if !p.compacting {
		p.shortened = true
		p.say("Codex compacted the session to fit the context window.")
	}
}

// begun flushes prior text and emits a step for a newly started built-in Codex tool item.
func (p *pass) begun(raw json.RawMessage) error {
	item, ok := appserver.ReadItem(raw)
	if !ok || item.Type == appserver.ItemUserMessage {
		return nil
	}
	p.flush()
	if item.Type == appserver.ItemFileChange && len(item.Changes) > 0 {
		p.t.mu.Lock()
		if p.t.changes == nil {
			p.t.changes = map[string][]appserver.Change{}
		}
		p.t.changes[item.ID] = item.Changes
		p.t.mu.Unlock()
	}
	call, ok := called(item)
	if !ok {
		return nil
	}
	p.started[item.ID] = call
	p.emit(provider.StreamEvent{Kind: provider.EventActivity, Text: "Codex: " + call.GetName()})
	return p.emit(provider.StreamEvent{Kind: provider.EventStep, Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
		ToolCalls: []*sessionsv1.ToolCall{call}, Reasoning: p.reasoning()}, Ran: true})
}

// completed records item completion, holding agent messages until subsequent items are known and emitting tool result steps.
func (p *pass) completed(raw json.RawMessage) error {
	item, ok := appserver.ReadItem(raw)
	if !ok {
		return nil
	}
	switch item.Type {
	case appserver.ItemAgentMessage, appserver.ItemPlan:
		p.flush()
		p.held = item.Text
		if strings.EqualFold(strings.TrimSpace(item.Phase), phaseCommentary) {
			p.step(true)
		}
		return nil
	case appserver.ItemReasoning:
		p.thought = append(p.thought, item.Summary...)
		p.thought = append(p.thought, item.Content...)
		return nil
	case appserver.ItemEnteredReview, appserver.ItemExitedReview:
		p.flush()
		if text := strings.TrimSpace(item.Review); text != "" {
			return p.emit(provider.StreamEvent{Kind: provider.EventStep, Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}})
		}
		return nil
	case appserver.ItemCompaction:
		p.compacted()
		return nil
	case appserver.ItemUserMessage, appserver.ItemDynamicTool:
		return nil
	}
	p.t.mu.Lock()
	recorded := p.t.changes[item.ID]
	delete(p.t.changes, item.ID)
	p.t.mu.Unlock()
	// Fall back to changes captured at item start or patch update if the completion omits them.
	if item.Type == appserver.ItemFileChange && len(item.Changes) == 0 {
		item.Changes = recorded
	}
	call, ok := p.started[item.ID]
	if !ok {
		if call, ok = called(item); !ok {
			log.Debug().Str("session", p.t.session).Str("kind", item.Type).Msg("Ignoring unsupported Codex item type")
			return nil
		}
		p.flush()
		if err := p.emit(provider.StreamEvent{Kind: provider.EventStep, Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
			ToolCalls: []*sessionsv1.ToolCall{call}, Reasoning: p.reasoning()}, Ran: true}); err != nil {
			return err
		}
	}
	delete(p.started, item.ID)
	delete(p.output, item.ID)
	result := provider.StreamEvent{Kind: provider.EventStep, Message: answered(item, call)}
	if item.Type == appserver.ItemFileChange && !slices.Contains(appserver.Unsuccessful, item.Status) {
		result.Paths = changedPaths(item.Changes)
	}
	return p.emit(result)
}

// changedPaths collects unique file paths touched by changes, including legacy move destinations.
func changedPaths(changes []appserver.Change) []string {
	var paths []string
	for _, change := range changes {
		paths = append(paths, change.Path, change.Kind.MovePath)
		// Legacy releases encode rename targets as a trailing diff suffix rather than MovePath.
		if _, moved, ok := strings.Cut(change.Diff, "\n\nMoved to: "); ok {
			paths = append(paths, strings.TrimSpace(moved))
		}
	}
	var out []string
	for _, path := range paths {
		if path = strings.TrimSpace(path); path != "" && !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	return out
}

// progress throttles and emits the latest output line for a running built-in tool call.
func (p *pass) progress(params json.RawMessage) {
	var delta struct {
		ItemID  string `json:"itemId"`
		Delta   string `json:"delta"`
		Message string `json:"message"`
	}
	if json.Unmarshal(params, &delta) != nil {
		return
	}
	call, ok := p.started[delta.ItemID]
	if !ok {
		return
	}
	shown := p.output[delta.ItemID]
	if shown == nil {
		shown = &progressed{}
		p.output[delta.ItemID] = shown
	}
	shown.text.WriteString(delta.Delta)
	// Retain only the trailing half of the buffer when output exceeds progressHeld.
	if held := shown.text.String(); len(held) > progressHeld {
		tail := strings.ToValidUTF8(held[len(held)-progressHeld/2:], "")
		shown.text.Reset()
		shown.text.WriteString(tail)
	}
	if time.Since(shown.told) < tick {
		return
	}
	shown.told = time.Now()
	line := strings.TrimSpace(delta.Message)
	if line == "" {
		lines := strings.Split(strings.TrimRight(shown.text.String(), "\n"), "\n")
		line = strings.TrimSpace(lines[len(lines)-1])
	}
	if line != "" {
		p.emit(provider.StreamEvent{Kind: provider.EventProgress, Call: call.GetId(), Tool: call.GetName(), Text: line})
	}
}

// Compact triggers Codex thread compaction for /compress, resuming a stored thread if not already loaded.
func (c *Codex) Compact(ctx context.Context, cfg *config.Config, route provider.Route, session string) (transport.Compaction, error) {
	t, err := c.thread(cfg.Profile(), session)
	if err != nil {
		return transport.Compaction{}, err
	}
	t.running.Lock()
	defer t.running.Unlock()
	// Keep the app server active across the compaction pass.
	defer t.serving()()
	held := c.kept(ctx, cfg, session)
	t.mu.Lock()
	loaded := t.loaded && t.id != ""
	t.mu.Unlock()
	if !loaded && held.ID == "" {
		return transport.Compaction{Said: "Nothing to compact yet because Codex has not run in this session.", Skipped: true}, nil
	}
	how, err := c.reaching(cfg, route)
	if err != nil {
		return transport.Compaction{}, own(route, provider.ErrInvalidRequest, err.Error())
	}
	prog, err := t.ready(ctx, cfg, route, c.directory(ctx, cfg, session), how)
	if err != nil {
		return transport.Compaction{}, err
	}
	p := &pass{t: t, prog: prog, cfg: cfg, route: route, request: &provider.Request{Model: route.Model, SessionID: session, Config: cfg},
		started: map[string]*sessionsv1.ToolCall{}, output: map[string]*progressed{}}
	t.mu.Lock()
	t.route, t.cfg = route, cfg
	loaded = t.loaded && t.id != ""
	t.mu.Unlock()
	if !loaded {
		resuming, cancel := context.WithTimeout(ctx, startWait)
		defer cancel()
		var answered appserver.ThreadResponse
		if err := prog.Call(resuming, appserver.MethodThreadResume, appserver.ThreadParams{ThreadID: held.ID}, &answered); err != nil {
			return transport.Compaction{}, p.refused("resume session thread", err)
		}
		if answered.ID() != held.ID {
			return transport.Compaction{}, own(route, provider.ErrServer, "Codex failed to resume this session's thread for compaction.")
		}
		// Leave shape empty so the next turn re-evaluates full thread configuration.
		t.mu.Lock()
		t.id, t.loaded, t.shape, t.model = held.ID, true, "", answered.Model
		t.mu.Unlock()
	}
	said, err := p.compact(ctx)
	return transport.Compaction{Said: said}, err
}

// compact runs thread/compact/start and waits until compaction completes.
func (p *pass) compact(ctx context.Context) (string, error) {
	inner := &pass{t: p.t, prog: p.prog, cfg: p.cfg, route: p.route, request: p.request, fn: p.fn, model: p.model, efforts: p.efforts, names: p.names,
		started: map[string]*sessionsv1.ToolCall{}, output: map[string]*progressed{}, compacting: true}
	t := p.t
	t.mu.Lock()
	t.turn = "starting"
	t.mu.Unlock()
	asking, cancel := context.WithTimeout(ctx, askWait)
	err := p.prog.Call(asking, appserver.MethodThreadCompact, appserver.ThreadNamed{ThreadID: t.id}, nil)
	cancel()
	if err != nil {
		t.mu.Lock()
		t.turn = ""
		t.mu.Unlock()
		return "", p.refused("compact session", err)
	}
	inner.turn = "starting"
	working, done := context.WithTimeout(ctx, compactMax)
	defer done()
	if _, err := inner.drive(working); err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return "", fmt.Errorf("Codex failed to compact the session within %s.", strs.Span(compactMax))
		}
		return "", err
	}
	return "Codex compacted the session to fit the context window.", nil
}
