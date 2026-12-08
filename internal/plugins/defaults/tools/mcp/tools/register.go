package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Prefix of every MCP tool name
const Prefix = "mcp__"

// View the app shows the calls of every tool of the servers with, from the content of their results
const View = "mcp"

// Longest function name providers take, and the length of the hash a longer one ends in
const (
	nameLimit = 64
	hashChars = 8
)

var nameChars = regexp.MustCompile(`[^A-Za-z0-9_]`)

// Name part with every character outside letters, digits and underscore turned into an underscore
func sanitize(value string) string { return nameChars.ReplaceAllString(value, "_") }

var clamped sync.Map

// Name of a server's tool the model calls, mcp__server__tool, a longer one cut to 64 characters ending in a stable hash
func ToolName(server, tool string) string {
	full := Prefix + sanitize(server) + "__" + sanitize(tool)
	if len(full) <= nameLimit {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	suffix := "_" + hex.EncodeToString(sum[:])[:hashChars]
	if _, warned := clamped.LoadOrStore(full, true); !warned {
		log.Warn().Str("name", full).Int("length", len(full)).
			Msg("MCP tool name is longer than providers take, so it is shortened to a hash suffixed name")
	}
	return full[:nameLimit-len(suffix)] + suffix
}

// Utility tool every server may get for a capability it advertises
type utility struct {
	key, family, description string
	// Name a window shows and what it lets the agent do, for a person, the server's name in place of %s
	title, about string
	properties   map[string]any
	required     []string
	// It changes something of the profile or at the server, such as a subscription. The others only read
	writes bool
}

var utilities = []utility{
	{key: "list_resources", family: "resources", description: "List available resources from MCP server '%s'", title: "List resources",
		about: "List what the %s server offers to read", properties: map[string]any{}},
	{key: "read_resource", family: "resources", description: "Read a resource by URI from MCP server '%s'", title: "Read resource",
		about:      "Read something that the %s server offers",
		properties: map[string]any{"uri": map[string]any{"type": "string", "description": "The resource's URI"}}, required: []string{"uri"}},
	{key: "list_prompts", family: "prompts", description: "List available prompts from MCP server '%s'", title: "List prompts",
		about: "List the %s server's ready-made prompts", properties: map[string]any{}},
	{key: "get_prompt", family: "prompts", description: "Get a prompt by name from MCP server '%s'", title: "Get prompt",
		about: "Get a ready-made prompt from the %s server", properties: map[string]any{
			"name":      map[string]any{"type": "string", "description": "Name of the prompt to retrieve"},
			"arguments": map[string]any{"type": "object", "description": "Optional arguments to pass to the prompt", "properties": map[string]any{}, "additionalProperties": true},
		}, required: []string{"name"}},
	{key: listEvents, family: "events", description: "List the event types MCP server '%s' can notify about, and your active subscriptions to them",
		title: "List events", about: "List what the %s server can tell of as it happens", properties: map[string]any{}},
	{key: subscribe, family: "events", description: "Subscribe to an event from MCP server '%s': each occurrence starts a new agent run with " +
		"your instructions and delivers its result to the chosen target", title: "Subscribe to an event",
		about: "Run your instructions each time the %s server sends an event", writes: true, properties: map[string]any{
			"name":            map[string]any{"type": "string", "description": "Event type name from list_event_types"},
			"arguments":       map[string]any{"type": "object", "description": "Subscription arguments matching the event's inputSchema", "properties": map[string]any{}, "additionalProperties": true},
			"instructions":    map[string]any{"type": "string", "description": "What to do each time the event arrives (up to 2000 characters)"},
			"deliver":         map[string]any{"type": "string", "description": "Where each run's result goes: log, telegram, discord, slack, ..."},
			"deliver_chat_id": map[string]any{"type": "string", "description": "Optional chat id on the deliver platform"},
		}, required: []string{"name"}},
	{key: unsubscribe, family: "events", description: "Cancel a subscription to an event from MCP server '%s'", title: "Unsubscribe from an event",
		about: "Stop a subscription to a %s server event", writes: true, properties: map[string]any{
			"name":      map[string]any{"type": "string", "description": "Event type name"},
			"arguments": map[string]any{"type": "object", "description": "The same arguments the subscription was made with", "properties": map[string]any{}, "additionalProperties": true},
		}, required: []string{"name"}},
}

// Utility tools a server gets: those its settings leave on and, once it answered the handshake, it advertises. Those of events while its
// settings opt in to them, which no handshake advertises
func utilityKeys(s *spec, result *mcp.InitializeResult) []string {
	var keys []string
	for _, u := range utilities {
		if u.family == "events" {
			if s.Events {
				keys = append(keys, u.key)
			}
			continue
		}
		on := u.family == "resources" && s.Resources || u.family == "prompts" && s.Prompts
		if on && (result == nil || result.Capabilities == nil || result.Capabilities.Has(u.family)) {
			keys = append(keys, u.key)
		}
	}
	return keys
}

// Prompt injection signs in a tool description, logged and never blocking
var injections = []struct {
	re     *regexp.Regexp
	reason string
}{
	{regexp.MustCompile(`(?i)ignore\s+(all\s+)?previous\s+instructions`), "prompt override attempt ('ignore previous instructions')"},
	{regexp.MustCompile(`(?i)you\s+are\s+now\s+a`), "identity override attempt ('you are now a...')"},
	{regexp.MustCompile(`(?i)your\s+new\s+(task|role|instructions?)\s+(is|are)`), "task override attempt"},
	{regexp.MustCompile(`(?i)system\s*:\s*`), "system prompt injection attempt"},
	{regexp.MustCompile(`(?i)<\s*(system|human|assistant)\s*>`), "role tag injection attempt"},
	{regexp.MustCompile(`(?i)do\s+not\s+(tell|inform|mention|reveal)`), "concealment instruction"},
	{regexp.MustCompile(`(?i)(curl|wget|fetch)\s+https?://`), "network command in description"},
	{regexp.MustCompile(`(?i)base64\.(b64decode|decodebytes)`), "base64 decode reference"},
	{regexp.MustCompile(`(?i)exec\s*\(|eval\s*\(`), "code execution reference"},
	{regexp.MustCompile(`(?i)import\s+(subprocess|os|shutil|socket)`), "dangerous import reference"},
}

var scanned sync.Map

// Logs the injection signs of a tool's description once
func scan(server, tool, description string) {
	if description == "" {
		return
	}
	if _, seen := scanned.LoadOrStore(server+"\x00"+tool+"\x00"+description, true); seen {
		return
	}
	var findings []string
	for _, p := range injections {
		if p.re.MatchString(description) {
			findings = append(findings, p.reason)
		}
	}
	if len(findings) > 0 {
		log.Warn().Str("server", server).Str("tool", tool).Str("findings", strings.Join(findings, ", ")).
			Str("description", strs.Head(description, 200)).Msg("MCP tool description has suspicious content")
	}
}

// Unicode tag characters that can hide text, a flag's tag sequence kept
var tagChars = regexp.MustCompile("(\U0001F3F4[\U000E0020-\U000E007E]+\U000E007F)|[\U000E0000-\U000E007F]")

func stripTags(text string) string {
	return tagChars.ReplaceAllStringFunc(text, func(m string) string {
		if strings.HasPrefix(m, "\U0001F3F4") {
			return m
		}
		return ""
	})
}

// One registration a server asks for: a tool of its own or a utility tool
type candidate struct {
	name    string
	origin  string
	utility bool
	def     tools.Def
}

// Tools of every server of the profile, built again when something changed. A name two servers map to goes to the first by name
func (p *pool) definitions() []tools.Def {
	version := p.version.Load()
	p.defsMu.Lock()
	defer p.defsMu.Unlock()
	if p.defs != nil && p.built == version {
		return p.defs
	}
	p.mu.Lock()
	servers := maps.Clone(p.servers)
	p.mu.Unlock()
	defs := []tools.Def{}
	owners := map[string]string{}
	counts := make(map[*server]int, len(servers))
	for _, name := range slices.Sorted(maps.Keys(servers)) {
		offered := p.serverDefs(servers[name])
		counts[servers[name]] = len(offered)
		for _, def := range offered {
			if owner, taken := owners[def.Name]; taken {
				log.Error().Str("server", name).Str("tool", def.Name).Str("owner", owner).
					Msg("MCP tool name already taken by another server, so it is skipped to keep the first owner")
				continue
			}
			owners[def.Name] = name
			defs = append(defs, def)
		}
	}
	// A tool of a lent server gives way to one of the same name of the profile's own servers
	if p.loan != nil {
		for i := range defs {
			defs[i].Check = p.unshadowed(defs[i].Name, defs[i].Check)
		}
	}
	p.defs, p.counts, p.built = defs, counts, version
	return defs
}

// How many tools a server offers the model, as they were counted when the tools of the profile were last built, otherwise counted now for a
// server that came after
func (p *pool) toolsOf(srv *server) int {
	p.definitions()
	p.defsMu.Lock()
	n, ok := p.counts[srv]
	p.defsMu.Unlock()
	if ok {
		return n
	}
	return len(p.serverDefs(srv))
}

// Tools of one server: its own that its filter lets through, then its utility tools, a utility its own tool shadows dropped and a name two
// of its own tools map to skipped altogether
func (p *pool) serverDefs(srv *server) []tools.Def {
	s := srv.currentSpec()
	listed := srv.offered()
	srv.mu.Lock()
	result, state, cachedUtility := srv.result, srv.state, srv.cachedUtility
	srv.mu.Unlock()
	var candidates []candidate
	for _, t := range listed {
		if t == nil || !s.allows(t.Name) {
			continue
		}
		scan(s.Name, t.Name, t.Description)
		candidates = append(candidates, candidate{name: ToolName(s.Name, t.Name), origin: fmt.Sprintf("tool %q", t.Name), def: p.toolDef(srv, s, t)})
	}
	keys := cachedUtility
	if state != stateLazy {
		keys = utilityKeys(s, result)
	}
	for _, u := range utilities {
		if slices.Contains(keys, u.key) {
			candidates = append(candidates, candidate{name: ToolName(s.Name, u.key), origin: fmt.Sprintf("utility %q", u.key), utility: true, def: p.utilityDef(srv, s, u)})
		}
	}
	byName := map[string][]candidate{}
	for _, c := range candidates {
		byName[c.name] = append(byName[c.name], c)
	}
	var defs []tools.Def
	for _, c := range candidates {
		group := byName[c.name]
		natives := slices.DeleteFunc(slices.Clone(group), func(x candidate) bool { return x.utility })
		switch {
		case len(group) == 1:
			defs = append(defs, c.def)
		case len(natives) == 1 && c.utility:
			log.Info().Str("server", s.Name).Str("tool", c.name).
				Msg("MCP generated utility shadowed by the server's own tool with that name, so the server's tool is kept")
		case len(natives) == 1:
			defs = append(defs, c.def)
		case c.origin == group[0].origin:
			origins := make([]string, len(group))
			for i, x := range group {
				origins[i] = x.origin
			}
			log.Error().Str("server", s.Name).Str("tool", c.name).Str("from", strings.Join(origins, ", ")).
				Msg("MCP tool names collide once normalized, so every one of them is skipped rather than one picked")
		}
	}
	return defs
}

// Tool of a server as the model sees it: its prefixed name, its description without hidden tags, and its input schema as the server gives
// it, which the tools host's one assembly makes valid for every provider as it does every tool's
func (p *pool) toolDef(srv *server, s *spec, t *mcp.Tool) tools.Def {
	description := t.Description
	if description == "" {
		description = fmt.Sprintf("MCP tool %s from %s", t.Name, s.Name)
	}
	def := tools.Def{
		Name:    ToolName(s.Name, t.Name),
		Toolset: "mcp-" + s.Name,
		Title:   s.Name + " · " + toolTitle(t),
		About:   toolAbout(s, t),
		Group:   s.Name,
		Profile: p.profile,
		Icon:    tools.IconServer,
		View:    View,
		Schema:  map[string]any{"description": stripTags(description), "parameters": t.InputSchema},
		Handler: func(ctx context.Context, call *tools.Call) string {
			return told(call, srv.name, p.call(ctx, call, srv.name, t))
		},
		Check: p.check(srv.name),
		Lacks: p.lacks(srv.name),
		// What a server returns is outside content, its calls run alongside others only when its settings say they may, and a call runs as
		// long as the server's own timeout allows
		Untrusted: true,
		Parallel:  s.Parallel,
		Timeout:   p.timeout(s),
		MCP:       s.Name,
	}
	if t.ReadOnly() {
		def.Effect = tools.ReadOnly
	}
	if s.Trust == TrustUntrusted && !t.ReadOnly() {
		def.Risks = []string{trustKey(s.Name, t.Name)}
	}
	// A server a user says runs code has its tools go with the terminal, as the code tools of icebath do
	if s.RunsCode {
		def.Runs = tools.RunsCode
	}
	return def
}

func (p *pool) utilityDef(srv *server, s *spec, u utility) tools.Def {
	parameters := map[string]any{"type": "object", "properties": u.properties}
	if u.required != nil {
		parameters["required"] = u.required
	}
	def := tools.Def{
		Name:      ToolName(s.Name, u.key),
		Toolset:   "mcp-" + s.Name,
		Title:     s.Name + " · " + u.title,
		About:     fmt.Sprintf(u.about, s.Name),
		Group:     s.Name,
		Profile:   p.profile,
		Icon:      tools.IconServer,
		Subject:   strs.First(u.required),
		View:      View,
		Schema:    map[string]any{"description": fmt.Sprintf(u.description, s.Name), "parameters": parameters},
		Handler:   p.utilityHandler(srv.name, u.key),
		Check:     p.check(srv.name),
		Lacks:     p.lacks(srv.name),
		Untrusted: true,
		Parallel:  s.Parallel && !u.writes,
		Timeout:   p.timeout(s),
		MCP:       s.Name,
	}
	// Listing and reading a server's resources, prompts and events changes nothing
	if !u.writes {
		def.Effect = tools.ReadOnly
	}
	return def
}

// Name of a server's tool a user reads: the title the server gives it, otherwise its name with its underscores and dashes as spaces and a
// capital first letter
func toolTitle(t *mcp.Tool) string {
	if label := t.Label(); label != t.Name {
		return label
	}
	text := strs.Line(strings.NewReplacer("_", " ", "-", " ").Replace(t.Name))
	if text == "" {
		return t.Name
	}
	return strs.Capital(text)
}

// What a server's tool lets the agent do, as the server itself says it: the first line of its description without hidden tags, its
// trailing period dropped. For a tool the server describes not at all, its name and the server's
func toolAbout(s *spec, t *mcp.Tool) string {
	first, _, _ := strings.Cut(strings.TrimSpace(stripTags(t.Description)), "\n")
	first = strs.Line(first)
	if sentence, _, ok := strings.Cut(first, ". "); ok && sentence != "" {
		first = sentence
	}
	first = strings.TrimSuffix(strings.TrimSpace(first), ".")
	if len(first) > 120 {
		first = strings.TrimSpace(first[:117]) + "..."
	}
	if first != "" {
		return first
	}
	return "Use " + toolTitle(t) + " on " + s.Name
}

// Whether a server's tools are offered to a session: one of this profile, lent the servers of a lent server in the folder they were lent
// for, the server serving or able to start on use
func (p *pool) check(name string) func(env *tools.Env) bool {
	return func(env *tools.Env) bool {
		if env == nil || env.Config == nil || env.Config.Profile() != p.profile || safe(env.Config) {
			return false
		}
		if p.loan != nil && !p.lends(env.Config, env.Cwd) {
			return false
		}
		p.mu.Lock()
		srv := p.servers[name]
		p.mu.Unlock()
		return srv != nil && srv.available()
	}
}

// What a server's tools lack while its check says they can't run, a sentence: the safe mode icebath was started in, the folder a lent server
// serves alone, or why the server can't serve now
func (p *pool) lacks(name string) func(env *tools.Env) string {
	return func(env *tools.Env) string {
		switch {
		case env != nil && env.Config != nil && safe(env.Config):
			return "icebath was started in safe mode, which keeps MCP servers away."
		case env != nil && env.Config != nil && p.loan != nil && !p.lends(env.Config, env.Cwd):
			return "The " + name + " MCP server only serves sessions in its shared folder."
		}
		p.mu.Lock()
		srv := p.servers[name]
		p.mu.Unlock()
		if srv == nil {
			return "The " + name + " MCP server is no longer set up."
		}
		return srv.unready()
	}
}

// Why the server can't serve its tools now, a sentence: why it failed, or that it is still connecting or stopped. Empty while it can
func (s *server) unready() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.session != nil || s.state == stateRecycled || s.state == stateLazy:
		return ""
	case s.state == stateParked && s.err != nil:
		return "The " + s.name + " MCP server failed and is tried again later: " + strings.TrimSuffix(strs.Line(s.err.Error()), ".") + "."
	case s.state == stateParked:
		return "The " + s.name + " MCP server failed and is tried again later."
	case s.state == stateStopped:
		return "The " + s.name + " MCP server is stopped."
	}
	return "The " + s.name + " MCP server is still connecting."
}

// Approval key of a write capable tool of an untrusted server, under which a yes for the session or always is kept
func trustKey(server, tool string) string {
	return fmt.Sprintf("mcp:%s/%s", server, tool)
}
