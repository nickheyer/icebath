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
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How often a turn looks for guidance and silence, how long sibling calls of icebath's tools are waited for once one came, how long a
// thread may take to start, and how long a turn icebath stops is given to say it stopped
const (
	tick       = 250 * time.Millisecond
	siblings   = 150 * time.Millisecond
	startWait  = 2 * time.Minute
	stopWait   = 10 * time.Second
	compactMax = 15 * time.Minute
	// Bytes of a running step's output kept to find its last line in
	progressHeld = 64 << 10
)

// Effort words every release of Codex takes for a turn, and those later releases take beside them
var (
	efforts = []string{"none", "minimal", "low", "medium", "high", "xhigh"}
	higher  = []string{"max", "ultra", "persistent"}
)

// Speed tiers of the session's requests as Codex names them
var tiers = map[string]string{"priority": "fast", "flex": "flex"}

// Phase of a message Codex writes while it works, before its answer
const phaseCommentary = "commentary"

// Names Codex takes for a tool of its thread
var toolName = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// serving marks the server busy, and returns its end, which wakes the sweep.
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

// One request of a session's turn on its Codex app: the thread taken up, the work started or gone on with, and what Codex did told as it
// comes, until Codex answers, calls tools of icebath's, fails or is stopped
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
	// A turn waiting on icebath's tools goes on in the thread as it was opened, so what a thread would be opened with now is made only for a
	// thread the request may open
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
			t.retire("This session's Codex thread settings changed, so the thread restarts.")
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
		// The app server the waiting turn ran in ended meanwhile, so the thread is opened as the settings say now
		o = t.opening(ctx, cfg, how, model, folder, said, request.Tools)
	}
	run := &pass{t: t, prog: prog, cfg: cfg, route: route, request: request, fn: fn, model: model, names: o.names, started: map[string]*sessionsv1.ToolCall{},
		output: map[string]*progressed{}, efforts: efforts}
	// Limits of the account Codex told while no pass ran reach the agent first, and those it told during the pass once the pass ends
	run.limited()
	defer run.limited()
	if err := run.open(ctx, o); err != nil {
		return nil, err
	}
	return run.run(ctx)
}

// Tools of the session the thread is offered as the profile's settings say, each under a name Codex takes, with the tool's own name by the
// name it is offered under. The tools of the MCP servers withheld, which Codex runs itself, are not offered, nor any MCP server's tool when
// Codex gets none of the profile's MCP servers
func (c *Codex) offer(cfg *config.Config, definitions []map[string]any, withheld map[string]bool) ([]appserver.DynamicTool, map[string]string) {
	which := cfg.GetString(codexappconfig.Tools)
	names := map[string]string{}
	if which == codexappconfig.None {
		return nil, names
	}
	off := cfg.GetString(codexappconfig.Servers) == codexappconfig.ServersOff
	var offered []appserver.DynamicTool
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
		// A tool name is at most 64 characters in the model API's grammar, so a longer one is cut there, with a number added when the
		// cut name is taken
		safe := strs.Head(toolName.ReplaceAllString(name, "_"), 64)
		for taken := 2; names[safe] != ""; taken++ {
			safe = strs.Head(toolName.ReplaceAllString(name, "_"), 60) + fmt.Sprintf("_%d", taken)
		}
		names[safe] = name
		offered = append(offered, appserver.DynamicTool{Name: safe, Description: cmp.Or(description, name), InputSchema: schema})
	}
	return offered, names
}

// Whether the request of the session offers a tool that runs commands, so the commands Codex runs of itself stand as its settings say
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

// Whether a tool does what Codex does itself: runs commands and keeps the processes they leave, or reads and changes the files of this
// computer, as the tool says of itself
func (c *Codex) ownWork(name string) bool {
	def, ok := c.tools.Def(name)
	return ok && (def.Paths != nil || def.Icon == tools.IconShell || def.Icon == tools.IconOutput)
}

// Whether a tool is of an MCP server the thread is not offered the tools of: one of the servers withheld, or any when off says Codex gets
// none of the profile's MCP servers
func (c *Codex) serverTool(name string, withheld map[string]bool, off bool) bool {
	def, ok := c.tools.Def(name)
	return ok && def.MCP != "" && (off || withheld[def.MCP])
}

// A line a running step printed last, and when it was last told
type progressed struct {
	text strings.Builder
	told time.Time
}

// One request of a turn on the Codex app: what it holds back until it knows what follows, the calls Codex made of its own tools and of
// icebath's, and how the turn ended
type pass struct {
	t       *thread
	prog    *appserver.Program
	cfg     *config.Config
	route   provider.Route
	request *provider.Request
	fn      provider.StreamFunc
	model   string
	// Efforts the model takes as the program listed them, nil when none is known
	efforts []string
	// Names of icebath's tools by the names the thread was offered them under
	names map[string]string
	// The turn under way
	turn string
	// What Codex said last, held until it is known whether more follows: the answer of the turn, otherwise a step of it
	held string
	// Reasoning still to go into a message
	thought []string
	// Calls of Codex's own tools started, by the item that makes each, and the output of the running ones
	started map[string]*sessionsv1.ToolCall
	output  map[string]*progressed
	// Plans Codex set in the turn
	plans int
	// Calls of icebath's tools that came, handed to the agent at once
	calls []*waiting
	// Guidance that could not go into the turn, sent as a turn of its own once it ends
	later []string
	// The model Codex answers with when it moved the turn to another, and how the turn failed when it did
	served  string
	failure *appserver.TurnError
	// When the program last said something
	heard time.Time
	// The pass compacts the thread rather than running a turn
	compacting bool
	// Codex shortened the thread on its own while the pass ran, which the answer of the pass reports
	shortened bool
}

// Tells the agent what the pass makes of what Codex does, which stops the pass when the agent can't take it. A step of Codex the session
// keeps has what Codex said and reasoned in it masked as a reply is, the arguments of its calls kept as they came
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

// Tells the user a line about the work
func (p *pass) say(text string) {
	p.emit(provider.StreamEvent{Kind: provider.EventStatus, Text: text})
}

// The thread of the session, taken up: the one loaded in the program, otherwise the one the session's record keeps resumed, otherwise a new
// one told what was said before, each with the plugins Codex says can't be used left off. MCP servers handed to Codex go back to icebath
// when Codex refuses the thread for its settings, or does not list them once the thread is open, and the thread is opened again with their
// tools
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
	// The servers go back to icebath once for a refusal, and the user was told why the thread starts again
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
				if p.fallback(&o, &retried, err) {
					told = true
					continue
				}
				if p.unplug(&plugins, err) {
					continue
				}
				log.Warn().Str("session", t.session).Str("thread", held.ID).AnErr("refusal", err).Msg("Codex could not resume a session's thread")
				p.say("Codex could not continue this session's thread, so it starts a new thread that is given the earlier conversation.")
				held = Bound{}
				continue
			}
		} else {
			if held.ID != "" && !told {
				p.say("This session's tools or the Codex folder changed, so Codex starts a new thread that is given the earlier conversation.")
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
				return p.refused("start a thread", err)
			}
			if id == "" {
				return own(p.route, provider.ErrServer, "Codex started a thread but did not return its id, so the work can't continue. Send your message again.")
			}
			fresh = true
		}
		if missing := p.unstarted(starting, o); len(missing) > 0 {
			mark := o.mark
			o = t.takeBack(p.cfg, o, missing)
			p.unlisted(slices.Sorted(maps.Keys(missing)), o.mark != mark)
			if fresh {
				// The thread just started holds nothing yet, so it goes rather than stay in Codex's folder beside the one that replaces it
				if err := forgetThread(starting, p.prog, home, id); err != nil {
					log.Debug().Str("session", t.session).Str("thread", id).Err(err).Msg("Could not remove a Codex thread started again with more tools")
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

// Resumes the thread of the id with what the opening says and the plugins left off, answering the model it runs on
func (p *pass) resume(ctx context.Context, o opening, id string, plugins map[string]any) (string, error) {
	resume := o.params
	resume.Config = withPlugins(o.params.Config, plugins)
	resume.ThreadID, resume.DeveloperInstructions = id, o.said
	var answered appserver.ThreadResponse
	if err := p.prog.Call(ctx, appserver.MethodThreadResume, resume, &answered); err != nil {
		return "", err
	}
	if answered.ID() != id {
		return "", fmt.Errorf("Codex took up the thread %q in place of %q.", answered.ID(), id)
	}
	return answered.Model, nil
}

// Starts a new thread with what the opening says, the plugins left off and what was said before, answering its id and the model it runs on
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

// Takes the MCP servers handed to Codex back to icebath, once, when Codex refused the thread for the settings it was handed while servers
// were among them: the refusal logged, the user told, and the opening made again without them. False for any other failure, when no server
// was handed, and when they went back already
func (p *pass) fallback(o *opening, retried *bool, err error) bool {
	refusal, ok := settingsRefused(err)
	if !ok || *retried || len(o.handed) == 0 {
		return false
	}
	*retried = true
	names := slices.Sorted(maps.Keys(o.handed))
	log.Warn().Str("session", p.t.session).Strs("servers", names).Str("refusal", refusal.Message).
		Msg("Codex refused the MCP servers handed to it, so icebath runs them")
	back := map[string]string{}
	for _, name := range names {
		back[name] = quoted(p.cfg, "Codex refused the settings it was handed: "+strs.Full(refusal.Message))
	}
	*o = p.t.takeBack(p.cfg, *o, back)
	p.say("Codex refused the MCP servers handed to it (" + strings.TrimRight(strings.TrimSpace(refusal.Message), ".") +
		"), so icebath runs them for this session.")
	return true
}

// Has the thread opened without the settings that leave Codex's plugins off, once, when Codex refused the thread for its settings with no MCP
// server left to take back, as a setting it can't read must not keep Codex from starting: the refusal logged, and the plugins left as Codex
// has them for the rest of the session's app server. False for any other failure, and when no plugin was left off
func (p *pass) unplug(plugins *map[string]any, err error) bool {
	refusal, ok := settingsRefused(err)
	if !ok || len(*plugins) == 0 {
		return false
	}
	t := p.t
	log.Warn().Str("session", t.session).Strs("plugins", slices.Sorted(maps.Keys(*plugins))).Str("refusal", refusal.Message).
		Msg("Codex refused the settings that leave its plugins off, so they stay as Codex has them")
	p.say("Codex refused the settings that leave off the plugins it says can't be used (" + strings.TrimRight(strings.TrimSpace(refusal.Message), ".") +
		"), so they stay as Codex has them.")
	*plugins = nil
	t.mu.Lock()
	if t.pluginsGen == t.gen {
		t.plugins = map[string]bool{}
	}
	t.mu.Unlock()
	return true
}

// Tells the user and the log that Codex did not start the servers named, which icebath runs for the session from now on, and whether the
// thread starts again offered their tools
func (p *pass) unlisted(names []string, offered bool) {
	log.Warn().Str("session", p.t.session).Strs("servers", names).Msg("Codex did not start MCP servers handed to it, so icebath runs them")
	which, them, their := "the MCP server "+names[0], "it", "its"
	if len(names) > 1 {
		which, them, their = "the MCP servers "+strs.And(names), "them", "their"
	}
	if offered {
		p.say("Codex did not start " + which + " handed to it, so icebath runs " + them + ", and the thread starts again with " + their + " tools.")
		return
	}
	p.say("Codex did not start " + which + " handed to it, so icebath runs " + them + " for this session.")
}

// MCP servers handed to the thread that Codex did not start once the thread is open, by their names in icebath, each with why, as the
// report of what the thread is handed says it: one Codex does not list among its own, and one it lists with the failure that kept it from
// its tools. Looked up in the session's own program once for each of its app servers and each server's settings. None when nothing was
// handed, and when Codex could not list them, so what it runs stays as handed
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
		log.Debug().Str("session", t.session).Err(err).Msg("Codex did not list its MCP servers, so the servers handed to it stay with it")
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
			missing[name] = "Codex did not start it."
		case failure != "":
			missing[name] = quoted(p.cfg, "Codex could not start it: "+strs.Full(failure))
		}
	}
	return missing
}

// The MCP servers the session's program lists, every page of them, each by its name with why Codex could not list its tools, empty for one
// whose tools it listed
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
	return nil, errors.New("Codex listed its MCP servers over more than 20 pages.")
}

// Settings that leave off each plugin of Codex installed and on that Codex says can't be used, as the session's own program lists them once
// for each of its app servers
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
		// An id with a dot in it can't be named in a setting of the thread
		if !usable && !strings.Contains(id, ".") {
			off["plugins."+id+".enabled"] = false
		}
	}
	return off
}

// Plugins of Codex installed and on as the session's own program lists them, by their ids, each with whether Codex says it can be used.
// None when Codex could not list them, false only when the request ended first, so they are listed again
func (p *pass) programPlugins(ctx context.Context) (map[string]bool, bool) {
	asking, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	known := map[string]bool{}
	var list appserver.PluginList
	if err := p.prog.Call(asking, appserver.MethodPluginList, map[string]any{}, &list); err != nil {
		log.Debug().Str("session", p.t.session).Err(err).Msg("Codex did not list its plugins, so none is left off")
		return known, ctx.Err() == nil
	}
	for _, plugin := range listedPlugins(p.cfg, list) {
		if !plugin.Enabled {
			continue
		}
		known[plugin.ID()] = plugin.Usable()
		if !plugin.Usable() && strings.Contains(plugin.ID(), ".") {
			log.Warn().Str("session", p.t.session).Str("plugin", plugin.ID()).Str("availability", plugin.Available).
				Msg("Codex says a plugin can't be used, and its id can't be named in the settings of a thread, so it stays on")
		}
	}
	return known, true
}

// Tells the agent the limits of Codex's account the program told since they were last told, as the windows of the route's provider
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

// Names the thread after the session, so it reads well among Codex's own threads
func (p *pass) name(ctx context.Context) {
	title := p.t.c.title(ctx, p.cfg, p.t.session)
	if title == "" {
		return
	}
	asking, cancel := context.WithTimeout(ctx, askWait)
	defer cancel()
	if err := p.prog.Call(asking, appserver.MethodThreadName, appserver.ThreadNameParams{ThreadID: p.t.id, Name: "icebath: " + title}, nil); err != nil {
		log.Debug().Str("session", p.t.session).Err(err).Msg("Codex did not take the name of the thread")
	}
}

// The request: a turn waiting on icebath's tools answered and gone on with, otherwise a new turn of what the request says now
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
				w.answer <- notRun("The agent went another way and did not run this call.")
			}
		}
		if all {
			if len(texts) > 0 {
				p.steer(ctx, texts)
			}
			return p.drive(ctx)
		}
		// The agent went another way: the turn that waited is stopped before the new one starts
		p.stop()
	} else if turn != "" {
		p.turn = turn
		p.stop()
	}
	if p.cfg.GetString(codexappconfig.Compaction) == codexappconfig.Early && t.nearlyFull(p.cfg) {
		p.say("Codex shortens the session first, as it nearly fills the model's window.")
		if _, err := p.compact(ctx); err != nil {
			p.say("Codex could not shorten the session: " + strs.Full(err.Error()))
		}
	}
	if len(texts) == 0 && len(media) == 0 {
		texts = []string{"Go on from where you stopped."}
	}
	if err := p.begin(ctx, texts, media); err != nil {
		return nil, err
	}
	return p.drive(ctx)
}

// What icebath's tool gave back, as the thread takes it: its text and its pictures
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

// Whether the last request of the thread filled the model's window past the share the profile compresses at
func (t *thread) nearlyFull(cfg *config.Config) bool {
	share := cast.ToFloat64(cfg.Get(contextsconfig.Threshold))
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.window > 0 && t.lastInput > 0 && float64(t.lastInput)/float64(t.window) >= share
}

// Starts a turn of the texts and pictures, with the model, effort, reasoning summary and speed the request asks for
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
	tier := tiers[strings.ToLower(strings.TrimSpace(asked))]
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
		return p.refused("start the work", err)
	}
	p.turn = answered.Turn.ID
	t.mu.Lock()
	t.turn, t.tier, t.tiers = cmp.Or(p.turn, "starting"), tier, true
	t.mu.Unlock()
	p.heard = time.Now()
	return nil
}

// Gives guidance the user sent into the turn running. What the turn does not take goes as a turn of its own once it ends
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
		log.Debug().Str("session", p.t.session).Err(err).Msg("Codex did not accept guidance into the running turn, so it is sent as a separate turn")
		p.later = append(p.later, texts...)
		return
	}
	p.emit(provider.StreamEvent{Kind: provider.EventActivity, Text: "Codex took the guidance into the work"})
}

// Takes what the program sends until the turn ends, the agent is handed icebath's tools to run, the program ends or the request is given
// up. A turn that ended goes on as a turn of its own with guidance it could not take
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
					// What Codex does can't be kept, so it is stopped rather than left working unseen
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
				return p.handOver(box), nil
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
				return nil, own(p.route, provider.ErrNetwork, fmt.Sprintf("Codex did not respond for %s, so the work was stopped. Silence in Codex app settings in /providers "+
					"sets the time limit.", strs.Span(silence)))
			}
		}
	}
}

// Hands the agent the calls of icebath's tools the thread made, with what Codex said before them, the turn waiting on their answers
func (p *pass) handOver(box *inbox) *provider.Response {
	// Calls the thread makes together come close behind each other
	deadline := time.After(siblings)
	for waiting := true; waiting; {
		select {
		case <-box.ready:
			for {
				item, ok := box.take()
				if !ok {
					break
				}
				if item.call != nil {
					p.calls = append(p.calls, item.call)
				} else if _, err := p.note(item.method, item.params); err != nil {
					log.Debug().Str("session", p.t.session).Err(err).Msg("Codex failed while it called icebath's tools")
				}
			}
		case <-deadline:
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
	return &provider.Response{Message: message, FinishReason: "tool_calls", Usage: p.usage(), Model: p.served, Compacted: p.shortened}
}

// The answer of the turn that ended: what Codex said last, with the reasoning before it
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

// The turn is over for the thread, however it ended, told to the measures
func (p *pass) settle(outcome string) {
	t := p.t
	t.mu.Lock()
	// The changes of files the turn's items named go with it: no item of an ended turn completes or asks later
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

// What the requests took since a response last told it, taken once: nil when the program told nothing of them. What a count told after a
// response, or while no response was made, goes with the next one. Codex counts the cached and the cache-written input inside the input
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

// Reasoning still to go into a message, taken out of the pass
func (p *pass) reasoning() string {
	text := strings.TrimSpace(strings.Join(p.thought, "\n"))
	p.thought = nil
	return text
}

// Keeps what Codex said and held back as a step of its own, as more followed it
func (p *pass) flush() {
	p.step(false)
}

// Keeps what Codex said and held back as a step of its own. A note Codex wrote while it worked, its commentary, is named as such on the
// step, so a reader of the history shows it or leaves it as the profile's display settings say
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

// Stops the turn running and waits a moment for Codex to say it stopped, keeping what it did before
func (p *pass) stop() {
	if p.turn == "" {
		return
	}
	turn := p.turn
	asking, cancel := context.WithTimeout(context.Background(), stopWait)
	defer cancel()
	if turn != "starting" {
		if err := p.prog.Call(asking, appserver.MethodTurnInterrupt, appserver.TurnInterruptParams{ThreadID: p.t.id, TurnID: turn}, nil); err != nil {
			log.Debug().Str("session", p.t.session).Err(err).Msg("Codex did not accept a turn's stop")
		}
	}
	p.t.mu.Lock()
	box := p.t.inbox
	p.t.mu.Unlock()
	defer func() {
		// Calls of icebath's tools the stopped turn still waits on are answered as given up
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

// Takes the user's guidance that came since the last look into the turn running
func (p *pass) guide(ctx context.Context) {
	host := p.request.Session
	if host == nil || host.Guidance == nil || p.turn == "" || p.turn == "starting" {
		return
	}
	texts, err := host.Guidance(ctx)
	if err != nil {
		log.Warn().Str("session", p.t.session).Err(err).Msg("The user's guidance could not be kept with the session")
	}
	if len(texts) > 0 {
		p.steer(ctx, texts)
	}
}

// Takes one notification of the program: what it says is told on, kept as a step, or held until what follows is known. Whether the turn
// ended, and a failure that stops the pass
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
			call, answer := planned(p.turn, p.plans, plan)
			if err := p.emit(provider.StreamEvent{Kind: provider.EventStep, Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
				ToolCalls: []*sessionsv1.ToolCall{call}, Reasoning: p.reasoning()}}); err != nil {
				return false, err
			}
			return false, p.emit(provider.StreamEvent{Kind: provider.EventStep, Message: answer})
		}
	case appserver.NoticeTurnDiff:
		p.emit(provider.StreamEvent{Kind: provider.EventActivity, Text: "Codex changes files"})
	case appserver.NoticeCompacted:
		p.compacted()
	case appserver.NoticeRateLimits:
		p.limited()
	case appserver.NoticeError:
		var notice appserver.ErrorNotice
		if json.Unmarshal(params, &notice) == nil {
			if notice.WillRetry {
				p.say("Codex had a failure and tries again: " + strs.Full(notice.Error.Message))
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
			text := "Codex answers with " + moved.ToModel
			if moved.FromModel != "" {
				text += " in place of " + moved.FromModel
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
				p.failure = &appserver.TurnError{Message: "Codex said the work failed and did not give a reason."}
			}
		case appserver.TurnInterrupted:
			if p.failure == nil && !p.compacting {
				p.say("Codex stopped the work before it was done.")
			}
		}
		return true, nil
	}
	return false, nil
}

// Shows a warning of the program once for each app server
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
	line := "Codex warns: " + strs.Full(text)
	if details = strings.TrimSpace(details); details != "" {
		line += " " + strs.Full(details)
	}
	p.say(line)
}

// Codex shortened the thread, which the user is told
func (p *pass) compacted() {
	p.t.mu.Lock()
	p.t.compactions++
	p.t.mu.Unlock()
	if !p.compacting {
		p.shortened = true
		p.say("Codex shortened the session to fit the model.")
	}
}

// An item began: what Codex said before it is a step of its own, and a call of one of Codex's own tools is kept as a step at once, marked as
// a call the agent did not run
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

// An item ended: what Codex said is held until it is known whether more follows, its reasoning kept for the message after it, and the
// result of one of its own tools kept as a step, with the files a change of them that succeeded changed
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
	// A change of files that ends naming none of them is the change its start or its patch named
	if item.Type == appserver.ItemFileChange && len(item.Changes) == 0 {
		item.Changes = recorded
	}
	call, ok := p.started[item.ID]
	if !ok {
		if call, ok = called(item); !ok {
			log.Debug().Str("session", p.t.session).Str("kind", item.Type).Msg("Codex made an item the Codex app does not show")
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

// Files the changes change, each once: the file each names, and the one a move takes it to
func changedPaths(changes []appserver.Change) []string {
	var paths []string
	for _, change := range changes {
		paths = append(paths, change.Path, change.Kind.MovePath)
		// Releases that name no move in the kind of a change write it after the diff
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

// Tells the last line a running step printed on its call, at most a few times a second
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
	// Only the last line is ever told, so a step that prints without end keeps no more than its tail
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

// Has Codex shorten the thread of the session, as /compress asks: the thread the session's record keeps taken up as it is when no app
// server holds it, its settings left for the session's next request to bring. Skipped when Codex has no thread of the session yet
func (c *Codex) Compact(ctx context.Context, cfg *config.Config, route provider.Route, session string) (transport.Compaction, error) {
	t, err := c.thread(cfg.Profile(), session)
	if err != nil {
		return transport.Compaction{}, err
	}
	t.running.Lock()
	defer t.running.Unlock()
	// The sweep leaves an app server alone while it compacts
	defer t.serving()()
	held := c.kept(ctx, cfg, session)
	t.mu.Lock()
	loaded := t.loaded && t.id != ""
	t.mu.Unlock()
	if !loaded && held.ID == "" {
		return transport.Compaction{Said: "There is nothing to shorten yet, because Codex has not worked in this session.", Skipped: true}, nil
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
			return transport.Compaction{}, p.refused("continue this session's thread", err)
		}
		if answered.ID() != held.ID {
			return transport.Compaction{}, own(route, provider.ErrServer, "Codex could not continue this session's thread, so there is nothing to shorten.")
		}
		// Taken up as it is: the session's next request takes it up again with what it runs with
		t.mu.Lock()
		t.id, t.loaded, t.shape, t.model = held.ID, true, "", answered.Model
		t.mu.Unlock()
	}
	said, err := p.compact(ctx)
	return transport.Compaction{Said: said}, err
}

// Has Codex shorten the thread and waits until it did: what it says of it as it goes, and a sentence of what came of it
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
		return "", p.refused("shorten the session", err)
	}
	inner.turn = "starting"
	working, done := context.WithTimeout(ctx, compactMax)
	defer done()
	if _, err := inner.drive(working); err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return "", fmt.Errorf("Codex did not shorten the session within %s.", strs.Span(compactMax))
		}
		return "", err
	}
	return "Codex shortened the session to fit the model.", nil
}
