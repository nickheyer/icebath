package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Prefix of every MCP tool name
const Prefix = "mcp__"

// View is the app view that shows the calls to every server tool, drawn from the content in their results
const View = "mcp"

// nameLimit is the maximum function name length that providers accept, and hashChars is the hash length at the end of a shortened name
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
	// The name a window shows and what the tool lets the agent do, for the user, with the server name in place of %s
	title, about string
	properties   map[string]any
	required     []string
	// The tool changes something in the profile or at the server, such as a subscription. The other utility tools only read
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

// utilityKeys returns the utility tools a server gets. A resource or prompt tool comes when its setting is on and, once the server
// answered the handshake, the server advertises the capability. The event tools come whenever the settings opt in, because no handshake
// advertises events.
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

// injection compiles a case blind injection pattern where \s is any Unicode space or the separators U+001C to U+001F, and \w is any
// letter, number or underscore. Python reads both classes that way in text, so a description spaced with no-break spaces or written in
// another script matches here exactly when it matches there.
func injection(pattern string) *regexp.Regexp {
	return regexp.MustCompile("(?i)" + strings.NewReplacer(`\s`, `[\t\n\v\f\r \x{1c}-\x{1f}\x{85}\p{Z}]`, `\w`, `[\p{L}\p{N}_]`).Replace(pattern))
}

// injections lists the prompt injection signs that scan logs for a tool description. A sign never blocks the tool. The override sign
// allows up to eight words between ignore and previous, all, above or prior, and up to eight more words before instructions.
var injections = []struct {
	re     *regexp.Regexp
	reason string
}{
	{injection(`ignore\s+(?:\w+\s+){0,8}(previous|all|above|prior)\s+(?:\w+\s+){0,8}instructions`),
		"prompt override attempt ('ignore previous instructions')"},
	{injection(`you\s+are\s+now\s+a`), "identity override attempt ('you are now a...')"},
	{injection(`your\s+new\s+(task|role|instructions?)\s+(is|are)`), "task override attempt"},
	{injection(`system\s*:\s*`), "system prompt injection attempt"},
	{injection(`<\s*(system|human|assistant)\s*>`), "role tag injection attempt"},
	{injection(`do\s+not\s+(tell|inform|mention|reveal)`), "concealment instruction"},
	{injection(`(curl|wget|fetch)\s+https?://`), "network command in description"},
	{injection(`base64\.(b64decode|decodebytes)`), "base64 decode reference"},
	{injection(`exec\s*\(|eval\s*\(`), "code execution reference"},
	{injection(`import\s+(subprocess|os|shutil|socket)`), "dangerous import reference"},
}

var scanned sync.Map

// scan logs the injection signs it finds in a tool description, once for each server, tool and description. The server chose the tool
// name and the description, so the log line shows both through mcp.Redact, which runs before the description is cut to 200 characters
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
		log.Warn().Str("server", server).Str("tool", mcp.Redact(tool)).Str("findings", strings.Join(findings, ", ")).
			Str("description", strs.Head(mcp.Redact(description), 200)).Msg("MCP tool description has suspicious content")
	}
}

// exact returns an identifier a server matches byte for byte, such as a resource URI or a prompt name, unchanged. An identifier with
// characters that term.StripToolMetadata removes is logged as a warning, because stripping it would break the match.
func exact(value, what string) string {
	if term.StripToolMetadata(value) != value {
		log.Warn().Str("what", what).Str("value", strconv.Quote(value)).
			Msg("MCP identifier carries invisible characters, so it is kept unchanged because the server matches it")
	}
	return value
}

// Schema keywords with values a server matches exactly, keywords with sample data for values, and keywords that map names to schemas
var (
	contractKeywords = []string{"enum", "const", "required", "$ref", "pattern", "dependentRequired", "discriminator"}
	dataKeywords     = []string{"default", "examples"}
	mapKeywords      = []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"}
)

// annotations returns a JSON schema with term.StripToolMetadata applied to every free text string in it at any depth: descriptions,
// titles, defaults and examples. Property names and the values under enum, const, required, $ref, pattern, dependentRequired and
// discriminator stay exact because the server matches them, and exact logs each identifier with invisible characters. contract marks
// a node under such a keyword, names marks the map from names to schemas under a keyword such as properties, and data marks a node
// under default or examples. The second result reports whether anything changed. An unchanged map or list comes back uncopied, and a
// changed map or list comes back as a copy, so the schema from the server is never modified. owner names what the schema belongs to in
// the warning exact logs, such as tool "do_work" or event "push"
func annotations(node any, owner string, contract, names, data bool) (any, bool) {
	switch v := node.(type) {
	case string:
		if contract {
			return exact(v, owner+" schema name or enum value"), false
		}
		stripped := term.StripToolMetadata(v)
		return stripped, stripped != v
	case map[string]any:
		if names {
			for name := range v {
				exact(name, owner+" schema name or enum value")
			}
		}
		schema := !names && !data && !contract
		var out map[string]any
		for key, value := range v {
			stripped, changed := annotated(key, value, owner, contract, data, schema)
			if !changed {
				continue
			}
			if out == nil {
				out = maps.Clone(v)
			}
			out[key] = stripped
		}
		if out == nil {
			return v, false
		}
		return out, true
	case []any:
		var out []any
		for i, item := range v {
			stripped, changed := annotations(item, owner, contract, false, data)
			if !changed {
				continue
			}
			if out == nil {
				out = slices.Clone(v)
			}
			out[i] = stripped
		}
		if out == nil {
			return v, false
		}
		return out, true
	}
	return node, false
}

// annotated passes the value under one map key through annotations. In a schema node, a keyword from contractKeywords,
// dataKeywords or mapKeywords marks its value, and a draft-07 dependencies map has a list of property names, which stays exact, or a
// schema for each name.
func annotated(key string, value any, owner string, contract, data, schema bool) (any, bool) {
	if dependencies, ok := value.(map[string]any); ok && schema && key == "dependencies" {
		var out map[string]any
		for name, dependency := range dependencies {
			_, listed := dependency.([]any)
			stripped, changed := annotations(dependency, owner, listed, false, false)
			if !changed {
				continue
			}
			if out == nil {
				out = maps.Clone(dependencies)
			}
			out[name] = stripped
		}
		if out == nil {
			return value, false
		}
		return out, true
	}
	return annotations(value, owner, contract || schema && slices.Contains(contractKeywords, key), schema && slices.Contains(mapKeywords, key),
		data || schema && slices.Contains(dataKeywords, key))
}

// shownLine returns text a server wrote as one line that a terminal shows safely: without the characters term.StripToolMetadata and
// term.SanitizeDisplay remove, and with every run of spaces and line breaks made one space
func shownLine(text string) string {
	return strs.Line(term.SanitizeDisplay(term.StripToolMetadata(text)))
}

// candidate is one registration that a server asks for: a server tool or a utility tool
type candidate struct {
	name    string
	origin  string
	utility bool
	def     tools.Def
}

// definitions returns the tools from every server in the profile and builds them again after a change. When two servers map to the
// same tool name, the server first by name keeps the tool.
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
	// A tool from a lent server gives way to a tool with the same name from a server in the profile
	if p.loan != nil {
		for i := range defs {
			defs[i].Check = p.unshadowed(defs[i].Name, defs[i].Check)
		}
	}
	p.defs, p.counts, p.built = defs, counts, version
	return defs
}

// toolsOf returns how many tools a server offers the model, counted when the profile tools were last built. A server added after that
// build is counted now.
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

// serverDefs returns the tools from one server: the server tools that its filter lets through, then its utility tools. A server tool
// shadows a utility tool with the same name, and every tool that shares a name with another server tool is skipped.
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

// toolDef returns a server tool the way the model sees it: the prefixed name, the description and every free text string in the input
// schema without Unicode TAG characters and bidirectional controls, and the input schema in the shape the server gives. The tools host
// later makes every tool schema valid for every provider.
func (p *pool) toolDef(srv *server, s *spec, t *mcp.Tool) tools.Def {
	description := t.Description
	if description == "" {
		description = fmt.Sprintf("MCP tool %s from %s", t.Name, s.Name)
	}
	parameters, _ := annotations(t.InputSchema, "tool "+strconv.Quote(t.Name), false, false, false)
	def := tools.Def{
		Name:    ToolName(s.Name, t.Name),
		Toolset: "mcp-" + s.Name,
		Title:   s.Name + " · " + toolTitle(t),
		About:   toolAbout(s, t),
		Group:   s.Name,
		Profile: p.profile,
		Icon:    tools.IconServer,
		View:    View,
		Schema:  map[string]any{"description": term.StripToolMetadata(description), "parameters": parameters},
		Handler: func(ctx context.Context, call *tools.Call) string {
			return told(call, srv.name, p.call(ctx, call, srv.name, t))
		},
		Check: p.check(srv.name),
		Lacks: p.lacks(srv.name),
		// The server returns outside content. Its calls run in parallel with other calls only when its settings allow parallel calls,
		// and each call runs for up to the server timeout.
		Untrusted: true,
		Parallel:  s.Parallel,
		Timeout:   p.timeout(s),
		MCP:       s.Name,
	}
	if t.ReadOnly() {
		def.Effect = tools.ReadOnly
	}
	// A server tool named as a browser driver drives a live page, and one named as a poller is polled, as the conventions of MCP tool
	// names say
	named := sanitize(t.Name)
	if at := strings.LastIndex(named, "__"); at >= 0 {
		named = named[at+2:]
	}
	def.Live = strings.HasPrefix(named, "browser_")
	def.Polls = strings.HasSuffix(named, "_poll") || strings.HasSuffix(named, "_get_result")
	if s.Trust == TrustUntrusted && !t.ReadOnly() {
		def.Risks = []string{trustKey(s.Name, t.Name)}
	}
	// Tools from a server that the user marks as running code go with the terminal, like the icebath code tools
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

// toolTitle returns the tool title for the user: the title that the server gives the tool, otherwise the tool name with underscores
// and dashes turned into spaces and a capital first letter. shownLine makes both safe to show.
func toolTitle(t *mcp.Tool) string {
	if label := t.Label(); label != t.Name {
		if title := shownLine(label); title != "" {
			return title
		}
	}
	text := shownLine(strings.NewReplacer("_", " ", "-", " ").Replace(t.Name))
	if text != "" {
		return strs.Capital(text)
	}
	// A name of only underscores and dashes shows unchanged, and a name of only invisible characters shows quoted with escapes
	if name := shownLine(t.Name); name != "" {
		return name
	}
	return strconv.Quote(t.Name)
}

// toolAbout returns what a server tool lets the agent do, taken from the server description: the first line of the description without
// escape sequences, control characters, Unicode TAG characters and bidirectional controls, and without a trailing period. A tool with
// no description gets a sentence with the tool title and the server name.
func toolAbout(s *spec, t *mcp.Tool) string {
	first, _, _ := strings.Cut(strings.TrimSpace(term.SanitizeDisplay(term.StripToolMetadata(t.Description))), "\n")
	first = strs.Line(first)
	if sentence, _, ok := strings.Cut(first, ". "); ok && sentence != "" {
		first = sentence
	}
	// A long line is cut by characters, never inside a character, to 120 characters with three periods at the end
	first = strs.Fit(strings.TrimSuffix(strings.TrimSpace(first), "."), 120, "...")
	if first != "" {
		return first
	}
	return "Use " + toolTitle(t) + " on " + s.Name
}

// check returns the test for whether a server offers its tools to a session: the session uses this profile, the session works in the
// shared folder when the server is lent, and the server serves or can start on first use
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

// lacks returns a sentence that says why the server tools cannot run while their check fails: icebath runs in safe mode, a lent server
// serves only its shared folder, or the server cannot serve now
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

// unready returns why the server can't serve its tools now in a sentence: why it failed, or that it is still connecting or stopped. It
// returns an empty text while the server can serve. The failure carries server text, so it shows through mcp.Redact, with the server
// references named the way the settings write them
func (s *server) unready() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.session != nil || s.state == stateRecycled || s.state == stateLazy:
		return ""
	case s.state == stateParked && s.err != nil:
		failure := s.spec.unrendered(mcp.Redact(strs.Line(s.err.Error())))
		return "The " + s.name + " MCP server failed and is tried again later: " + strings.TrimSuffix(failure, ".") + "."
	case s.state == stateParked:
		return "The " + s.name + " MCP server failed and is tried again later."
	case s.state == stateStopped:
		return "The " + s.name + " MCP server is stopped."
	}
	return "The " + s.name + " MCP server is still connecting."
}

// trustKey returns the approval key for a write capable tool on an untrusted server. icebath keeps a yes for the session or for always
// under this key.
func trustKey(server, tool string) string {
	return fmt.Sprintf("mcp:%s/%s", server, tool)
}
