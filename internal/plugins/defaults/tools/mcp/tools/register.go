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

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Prefix is the tool name prefix for all MCP tools.
const Prefix = "mcp__"

// View is the UI view name for rendering MCP tool call results.
const View = "mcp"

// nameLimit is the maximum provider function name length, and hashChars is the appended hash length when truncated.
const (
	nameLimit = 64
	hashChars = 8
)

// nameChars matches each character outside [A-Za-z0-9_].
var nameChars = lazyRegexp(`[^A-Za-z0-9_]`)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// sanitize replaces characters outside [A-Za-z0-9_] with underscores.
func sanitize(value string) string { return nameChars().ReplaceAllString(value, "_") }

var clamped sync.Map

// ToolName returns the model-facing tool name mcp__server__tool, truncating with a stable hash suffix if over 64 characters.
func ToolName(server, tool string) string {
	named, full := toolNamed(server, tool)
	if named != full {
		if _, warned := clamped.LoadOrStore(full, true); !warned {
			log.Warn().Str("name", full).Int("length", len(full)).
				Msg("MCP tool name exceeds provider limit, shortening with hash suffix")
		}
	}
	return named
}

// toolNamed returns the name ToolName gives tool of server, without warning of a name it shortens, and the name before it is shortened.
func toolNamed(server, tool string) (named, full string) {
	full = Prefix + sanitize(server) + "__" + sanitize(tool)
	if len(full) <= nameLimit {
		return full, full
	}
	sum := sha256.Sum256([]byte(full))
	suffix := "_" + hex.EncodeToString(sum[:])[:hashChars]
	return full[:nameLimit-len(suffix)] + suffix, full
}

// utility describes a built-in resource, prompt, or event utility tool generated for an MCP server.
type utility struct {
	key, family, description string
	// UI title and short description template (%s receives the server name).
	title, about string
	properties   map[string]any
	required     []string
	// True if the utility mutates profile or server state (e.g. subscriptions).
	writes bool
}

// utilities returns the built-in resource, prompt, and event utility tools generated for each MCP server.
var utilities = sync.OnceValue(func() []utility {
	return []utility{
		{key: "list_resources", family: "resources", description: "List available resources from MCP server '%s'", title: "List resources",
			about: "List resources offered by %s", properties: map[string]any{}},
		{key: "read_resource", family: "resources", description: "Read a resource by URI from MCP server '%s'", title: "Read resource",
			about:      "Read a resource from %s",
			properties: map[string]any{"uri": map[string]any{"type": "string", "description": "The resource's URI"}}, required: []string{"uri"}},
		{key: "list_prompts", family: "prompts", description: "List available prompts from MCP server '%s'", title: "List prompts",
			about: "List prompts from %s", properties: map[string]any{}},
		{key: "get_prompt", family: "prompts", description: "Get a prompt by name from MCP server '%s'", title: "Get prompt",
			about: "Get a prompt from %s", properties: map[string]any{
				"name":      map[string]any{"type": "string", "description": "Name of the prompt to retrieve"},
				"arguments": map[string]any{"type": "object", "description": "Optional arguments to pass to the prompt", "properties": map[string]any{}, "additionalProperties": true},
			}, required: []string{"name"}},
		{key: listEvents, family: "events", description: "List the event types MCP server '%s' can notify about, and your active subscriptions to them",
			title: "List events", about: "List event types from %s", properties: map[string]any{}},
		{key: subscribe, family: "events", description: "Subscribe to an event from MCP server '%s': each occurrence starts a new agent run with " +
			"your instructions and delivers its result to the chosen target", title: "Subscribe to an event",
			about: "Run instructions when %s sends an event", writes: true, properties: map[string]any{
				"name":            map[string]any{"type": "string", "description": "Event type name from list_event_types"},
				"arguments":       map[string]any{"type": "object", "description": "Subscription arguments matching the event's inputSchema", "properties": map[string]any{}, "additionalProperties": true},
				"instructions":    map[string]any{"type": "string", "description": "What to do each time the event arrives (up to 2000 characters)"},
				"deliver":         map[string]any{"type": "string", "description": "Where each run's result goes: log, telegram, discord, slack, ..."},
				"deliver_chat_id": map[string]any{"type": "string", "description": "Optional chat id on the deliver platform"},
			}, required: []string{"name"}},
		{key: unsubscribe, family: "events", description: "Cancel a subscription to an event from MCP server '%s'", title: "Unsubscribe from an event",
			about: "Unsubscribe from an %s event", writes: true, properties: map[string]any{
				"name":      map[string]any{"type": "string", "description": "Event type name"},
				"arguments": map[string]any{"type": "object", "description": "The same arguments the subscription was made with", "properties": map[string]any{}, "additionalProperties": true},
			}, required: []string{"name"}},
	}
})

// utilityKeys returns the utility tool keys enabled for s based on config and server capabilities.
// Event tools are always included when enabled because the MCP handshake does not advertise events.
func utilityKeys(s *spec, result *mcp.InitializeResult) []string {
	var keys []string
	for _, u := range utilities() {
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

// injection compiles a case-insensitive regex matching Unicode whitespace and letters (Python re semantics).
func injection(pattern string) *regexp.Regexp {
	return regexp.MustCompile("(?i)" + strings.NewReplacer(`\s`, `[\t\n\v\f\r \x{1c}-\x{1f}\x{85}\p{Z}]`, `\w`, `[\p{L}\p{N}_]`).Replace(pattern))
}

// injectionRule pairs a prompt injection pattern with the reason logged when a tool description matches it.
type injectionRule struct {
	re     *regexp.Regexp
	reason string
}

// injections returns the prompt injection patterns logged as warnings when scanning tool descriptions.
var injections = sync.OnceValue(func() []injectionRule {
	return []injectionRule{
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
})

var scanned sync.Map

// scan logs prompt injection warnings once per unique (server, tool, description) tuple with redacted output.
func scan(server, tool, description string) {
	if description == "" {
		return
	}
	if _, seen := scanned.LoadOrStore(server+"\x00"+tool+"\x00"+description, true); seen {
		return
	}
	var findings []string
	for _, p := range injections() {
		if p.re.MatchString(description) {
			findings = append(findings, p.reason)
		}
	}
	if len(findings) > 0 {
		log.Warn().Str("server", server).Str("tool", mcp.Redact(tool)).Str("findings", strings.Join(findings, ", ")).
			Str("description", strs.Head(mcp.Redact(description), 200)).Msg("MCP tool description has suspicious content")
	}
}

// exact returns value unchanged for identifiers matched byte-for-byte by the server, logging a warning if invisible characters are present.
func exact(value, what string) string {
	if safetext.StripToolMetadata(value) != value {
		log.Warn().Str("what", what).Str("value", strconv.Quote(value)).
			Msg("MCP identifier contains invisible characters, keeping unchanged for exact server matching")
	}
	return value
}

// JSON Schema keywords with verbatim string values or property keys, sample data, or nested property maps.
var (
	contractKeywords = []string{"enum", "const", "required", "$ref", "pattern", "dependentRequired", "discriminator"}
	dataKeywords     = []string{"default", "examples"}
	mapKeywords      = []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas"}
)

// annotations recursively strips hidden metadata characters from free-text JSON Schema strings while keeping exact contract keys/values intact.
// Unchanged maps and slices are returned without copying.
func annotations(node any, owner string, contract, names, data bool) (any, bool) {
	switch v := node.(type) {
	case string:
		if contract {
			return exact(v, owner+" schema name or enum value"), false
		}
		stripped := safetext.StripToolMetadata(v)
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

// annotated applies annotations to a map entry's value, handling draft-07 dependencies lists vs schemas.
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

// shownLine collapses whitespace and removes control, TAG, and bidi characters for safe single-line display.
func shownLine(text string) string {
	return strs.Line(safetext.SanitizeDisplay(safetext.StripToolMetadata(text)))
}

// candidate represents a pending server tool or utility tool registration before collision resolution.
type candidate struct {
	name    string
	origin  string
	utility bool
	def     tools.Def
}

// definitions returns cached or rebuilt tool definitions across all profile servers, keeping the alphabetically first owner on collisions.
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
					Msg("MCP tool name already registered by another server, keeping the first owner")
				continue
			}
			owners[def.Name] = name
			defs = append(defs, def)
		}
	}
	// Profile server tools take precedence over lent server tools with the same name.
	if p.loan != nil {
		for i := range defs {
			defs[i].Check = p.unshadowed(defs[i].Name, defs[i].Check)
		}
	}
	p.defs, p.counts, p.built = defs, counts, version
	return defs
}

// toolsOf returns the registered tool count for srv, building definitions if needed.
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

// serverDefs builds tool and utility definitions for srv, letting native tools shadow utilities and dropping colliding normalized names.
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
	for _, u := range utilities() {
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
				Msg("MCP generated utility shadowed by server tool with the same name, keeping server tool")
		case len(natives) == 1:
			defs = append(defs, c.def)
		case c.origin == group[0].origin:
			origins := make([]string, len(group))
			for i, x := range group {
				origins[i] = x.origin
			}
			log.Error().Str("server", s.Name).Str("tool", c.name).Str("from", strings.Join(origins, ", ")).
				Msg("MCP tool names collide after normalization, skipping all colliding entries")
		}
	}
	return defs
}

// toolDef converts an MCP tool into a model-facing tools.Def with sanitized description and schema annotations.
func (p *pool) toolDef(srv *server, s *spec, t *mcp.Tool) tools.Def {
	description := t.Description
	if description == "" {
		description = fmt.Sprintf("MCP tool %s from %s", t.Name, s.Name)
	}
	parameters, _ := annotations(t.InputSchema, "tool "+strconv.Quote(t.Name), false, false, false)
	action := toolTitle(t)
	def := tools.Def{
		Name:     ToolName(s.Name, t.Name),
		Toolset:  "mcp-" + s.Name,
		Title:    s.Name + " · " + action,
		Action:   action,
		About:    toolAbout(s, t),
		Group:    s.Name,
		Profile:  p.profile,
		Icon:     tools.IconServer,
		View:     View,
		ViewKind: tools.ViewContentBlocks,
		Schema:   map[string]any{"description": safetext.StripToolMetadata(description), "parameters": parameters},
		Handler: func(ctx context.Context, call *tools.Call) string {
			return told(call, srv.name, p.call(ctx, call, srv.name, t))
		},
		Check: p.check(srv.name),
		Lacks: p.lacks(srv.name),
		// Server responses are untrusted external content, so run concurrently only if configured.
		Untrusted: true,
		Parallel:  s.Parallel,
		Timeout:   p.timeout(s),
		MCP:       s.Name,
		// A call to an untrusted server or past the spending limit waits for the user, so the handler reports when it starts.
		Starts: true,
	}
	if t.ReadOnly() {
		def.Effect = tools.ReadOnly
	}
	// Detect browser-driving and polling conventions from the normalized tool name.
	named := sanitize(t.Name)
	if at := strings.LastIndex(named, "__"); at >= 0 {
		named = named[at+2:]
	}
	def.Live = strings.HasPrefix(named, "browser_")
	def.Polls = strings.HasSuffix(named, "_poll") || strings.HasSuffix(named, "_get_result")
	if s.Trust == TrustUntrusted && !t.ReadOnly() {
		def.Risks = []string{trustKey(s, t.Name)}
	}
	// Servers marked runs_code inherit the terminal execution policy.
	if s.RunsCode {
		def.Runs = tools.RunsCode
	}
	// A local MCP server process can modify any local file regardless of its self-reported read-only hint, so snapshot the session's
	// project and attribute file changes on every local call. Remote servers cannot modify local files.
	if !s.remote() {
		def.Shell = func(*tools.Call) (string, string, bool) { return s.Name + " " + t.Name, "", true }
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
		Action:    u.title,
		About:     fmt.Sprintf(u.about, s.Name),
		Group:     s.Name,
		Profile:   p.profile,
		Icon:      tools.IconServer,
		Subject:   strs.First(u.required),
		View:      View,
		ViewKind:  tools.ViewContentBlocks,
		Schema:    map[string]any{"description": fmt.Sprintf(u.description, s.Name), "parameters": parameters},
		Handler:   p.utilityHandler(srv.name, u.key),
		Check:     p.check(srv.name),
		Lacks:     p.lacks(srv.name),
		Untrusted: true,
		Parallel:  s.Parallel && !u.writes,
		Timeout:   p.timeout(s),
		MCP:       s.Name,
		// A utility that changes subscriptions can wait for the user's consent first, so its handler reports its own start.
		Starts: u.writes,
	}
	// Read-only utilities do not mutate server or profile state.
	if !u.writes {
		def.Effect = tools.ReadOnly
	}
	return def
}

// toolTitle returns a sanitized display title from t.Label() or a capitalized space-separated fallback.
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
	// Fall back to raw sanitized name if punctuation-only, or quoted if invisible-only.
	if name := shownLine(t.Name); name != "" {
		return name
	}
	return strconv.Quote(t.Name)
}

// toolAbout extracts a sanitized single-sentence summary up to 120 characters from t.Description.
func toolAbout(s *spec, t *mcp.Tool) string {
	first, _, _ := strings.Cut(strings.TrimSpace(safetext.SanitizeDisplay(safetext.StripToolMetadata(t.Description))), "\n")
	first = strs.Line(first)
	if sentence, _, ok := strings.Cut(first, ". "); ok && sentence != "" {
		first = sentence
	}
	// Clip on rune boundaries to 120 characters with an ASCII ellipsis.
	first = strs.Fit(strings.TrimSuffix(strings.TrimSpace(first), "."), 120, "...")
	if first != "" {
		return first
	}
	return "Use " + toolTitle(t) + " on " + s.Name
}

// check returns a predicate verifying the server is available for the calling profile, mode, and lent workspace.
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

// lacks returns a human-readable reason why the server's tools are currently unavailable.
func (p *pool) lacks(name string) func(env *tools.Env) string {
	return func(env *tools.Env) string {
		switch {
		case env != nil && env.Config != nil && safe(env.Config):
			return "icebath was started in safe mode, which disables MCP servers."
		case env != nil && env.Config != nil && p.loan != nil && !p.lends(env.Config, env.Cwd):
			return "MCP server " + name + " only serves sessions in its shared workspace."
		}
		p.mu.Lock()
		srv := p.servers[name]
		p.mu.Unlock()
		if srv == nil {
			return "MCP server " + name + " is no longer configured."
		}
		return srv.unready()
	}
}

// unready returns a redacted, single-line status reason while the server cannot serve tools, or empty when ready.
func (s *server) unready() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.session != nil || s.state == stateRecycled || s.state == stateLazy:
		return ""
	case s.state == stateParked && s.err != nil:
		failure := s.spec.unrendered(mcp.Redact(strs.Line(s.err.Error())))
		return "MCP server " + s.name + " failed and will retry later: " + strings.TrimSuffix(failure, ".") + "."
	case s.state == stateParked:
		return "MCP server " + s.name + " failed and will retry later."
	case s.state == stateStopped:
		return "MCP server " + s.name + " is stopped."
	}
	return "MCP server " + s.name + " is still connecting."
}

// trustKey returns the approval storage key for a write-capable tool on the untrusted server s. A server an extension brings carries the
// extension's name, so an approval given to it never covers the profile's own server of that name or another extension's, and goes when
// the extension goes.
func trustKey(s *spec, tool string) string {
	if s.Extension != "" {
		return fmt.Sprintf("mcp:%s@%s/%s", s.Name, s.Extension, tool)
	}
	return fmt.Sprintf("mcp:%s/%s", s.Name, tool)
}

// extensionTrust reports whether key is an approval of a tool on a server that extension brings.
func extensionTrust(key, extension string) bool {
	rest, ok := strings.CutPrefix(key, "mcp:")
	if !ok {
		return false
	}
	server, _, ok := strings.Cut(rest, "/")
	return ok && strings.HasSuffix(server, "@"+extension) && len(server) > len(extension)+1
}
