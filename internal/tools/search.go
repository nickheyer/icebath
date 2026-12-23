package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/toolsearch"
)

// Bridge tool names for on-demand tool discovery, schema inspection, and invocation.
const (
	SearchTool   = toolsearch.SearchTool
	DescribeTool = toolsearch.DescribeTool
	CallTool     = toolsearch.CallTool
)

// Reach controls whether a tool is sent in every request or deferred to tool search.
type Reach int

const (
	// Deferred and discovered via tool_search (default for plugin and MCP tools).
	Found Reach = iota
	// Included directly in every request (core session tools).
	Listed
	// Built-in tool that is deferred unless explicitly listed.
	Rare
)

// Searching holds resolved tool-search configuration for a profile.
type Searching struct {
	// Mode for tool search and its listing: "auto", "on", or "off".
	Enabled, Listing string
	// Context-window percentage threshold for enabling tool search in auto mode (also caps listing budget).
	Share float64
	// Token budget for the tool_search listing, max results per query, and default results per query.
	ListingTokens, Most, Default int
	// Tool names explicitly forced into deferred search or direct listing.
	Defer, Listed []string
}

// SearchingOf reads and clamps tool-search settings from cfg, accepting boolean-like aliases for modes.
func SearchingOf(cfg *config.Config) Searching {
	most := bounded(cfg.Get(toolsconfig.SearchMost), 25, 1, 50)
	share := cast.ToFloat64(cfg.Get(toolsconfig.SearchShare))
	return Searching{
		Enabled:       switched(cfg.GetString(toolsconfig.SearchEnabled)),
		Listing:       switched(cfg.GetString(toolsconfig.SearchListing)),
		Share:         min(max(share, 0), 100),
		ListingTokens: bounded(cfg.Get(toolsconfig.SearchListingTokens), 4000, 200, 60000),
		Most:          most,
		Default:       min(bounded(cfg.Get(toolsconfig.SearchDefault), 5, 1, 50), most),
		Defer:         trimmed(cfg.GetStringSlice(toolsconfig.SearchDefer)),
		Listed:        trimmed(cfg.GetStringSlice(toolsconfig.SearchListed)),
	}
}

// switched normalizes a config mode string ("on", "off", or "auto").
func switched(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case toolsconfig.SearchOn, "true", "yes", "1":
		return toolsconfig.SearchOn
	case toolsconfig.SearchOff, "false", "no", "0":
		return toolsconfig.SearchOff
	}
	return toolsconfig.SearchAuto
}

// bounded parses an integer setting clamped to [least, most], falling back to fallback on error or nil.
func bounded(value any, fallback, least, most int) int {
	n, err := cast.ToIntE(value)
	if err != nil || value == nil {
		n = fallback
	}
	return min(max(n, least), most)
}

// trimmed trims whitespace from each entry in names and drops empty strings.
func trimmed(names []string) []string {
	var out []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// Why returns a user-facing explanation of why def is deferred to tool search, or "" if included directly.
func (s Searching) Why(def Def) string {
	switch {
	case toolsearch.Bridge(def.Name), slices.Contains(s.Listed, def.Name):
		return ""
	case slices.Contains(s.Defer, def.Name):
		return "Configured in deferred tools list"
	case def.Search == Listed:
		return ""
	case def.Search == Rare:
		return "Specialized built-in tool"
	case def.MCP != "":
		return "Tool from " + def.MCP + " MCP server"
	}
	return "Not a core session tool"
}

// Threshold returns the token threshold in a context window of the given size, defaulting to models.DefaultContext.
func (s Searching) Threshold(window int) int {
	if window <= 0 {
		window = models.DefaultContext
	}
	return int(float64(window) * s.Share / 100)
}

// Budget returns the maximum token budget for the tool_search listing in the given context window.
func (s Searching) Budget(window int) int {
	return max(min(s.ListingTokens, s.Threshold(window)), 0)
}

// On reports whether tool search should be enabled given deferred count, token usage, and window size.
func (s Searching) On(found, tokens, window int) bool {
	switch {
	case found == 0, s.Enabled == toolsconfig.SearchOff:
		return false
	case s.Enabled == toolsconfig.SearchOn:
		return true
	}
	return tokens >= s.Threshold(window)
}

// Assembly describes the assembled tool set and prompt definitions for a session request.
type Assembly struct {
	Searching Searching
	// Tools sent in requests (direct tools plus bridge tools when search is on) and their serialized provider schemas.
	Defs        []Def
	Definitions []map[string]any
	// Tools deferred to tool_search (empty when search is off).
	Deferred []Def
	// Whether tool search is active, reason if disabled despite deferred tools, and whether bridge tools themselves were disabled.
	On    bool
	Off   string
	Muted bool
	// Deferred tool count, deferred schema tokens, activation threshold, and listing token budget.
	Found, Tokens, Threshold, Budget int
	// Format of the cached tool_search description listing.
	Form toolsearch.Form
	// Live tool groups missing from the cached tool_search listing, and listed groups no longer present.
	Unlisted, Gone []string
}

// KeptSearch is the Env.Keep key for the pinned tool_search description so prompt caches stay stable across turns.
const KeptSearch = "tool_search"

// searchPin caches the rendered tool_search description, listing form, and group counts across turns.
type searchPin struct {
	Description string          `json:"description"`
	Form        toolsearch.Form `json:"form"`
	Groups      map[string]int  `json:"groups"`
}

// Assemble partitions offered tools into direct and deferred sets, switches to bridge tools if tool search is active,
// and caches the tool_search description on env for prompt-cache stability. Code-execution tools are withheld if no command tool is offered.
func (r *Registry) Assemble(env *Env, offered []Def) Assembly {
	root := r.root()
	offered = root.withhold(env, offered)
	// Assembly fixes the session's offered snapshot before any definition is built, so schemas fit against what the request carries.
	env.offered = offeredNames(offered)
	s := SearchingOf(env.Config)
	out := Assembly{Searching: s}
	scope := &searched{host: root, env: *env, settings: s, deferred: map[string]Def{}, listed: map[string]bool{}}
	var kept, listed, deferred []Def
	for _, def := range offered {
		switch {
		case toolsearch.Bridge(def.Name):
			continue
		case s.Why(def) == "":
			listed = append(listed, def)
			scope.listed[def.Name] = true
		default:
			deferred = append(deferred, def)
			scope.deferred[def.Name] = def
		}
		kept = append(kept, def)
	}
	scope.order = deferred
	env.search = scope
	out.Found, out.Threshold, out.Budget = len(deferred), s.Threshold(env.Window), s.Budget(env.Window)
	if len(deferred) > 0 {
		out.Tokens = env.tokens("", Definitions(deferred, env))
	}
	out.On = s.On(len(deferred), out.Tokens, env.Window)
	if out.On && root.bridgeOff(env.Config) {
		out.On, out.Off, out.Muted = false, "Tool search bridge tools are disabled.", true
	}
	// A hosted agent runs only its sandboxed tools, and the bridge tools are not among them.
	if out.On && env.Hosted() {
		out.On, out.Off = false, "Tool search is off for a hosted agent."
	}
	switch {
	case out.Found == 0 || out.On:
	case s.Enabled == toolsconfig.SearchOff:
		out.Off = "Tool search is turned off."
	case out.Off == "":
		out.Off = fmt.Sprintf("Off: %s below %s threshold.", strs.Count(out.Tokens, "token"), strs.Count(out.Threshold, "token"))
	}
	scope.on = out.On
	if !out.On {
		out.Defs = kept
		out.Definitions = Definitions(kept, env)
		return out
	}
	pin := root.keptSearch(env, s, scope, out.Budget)
	out.told(pin, deferred)
	out.Deferred = deferred
	out.Defs = append(listed, root.bridges(pin.Description, s.Default)...)
	out.Definitions = Definitions(out.Defs, env)
	return out
}

// keptSearch returns the pinned tool_search description and metadata, generating and caching it on first use.
func (r *Registry) keptSearch(env *Env, s Searching, scope *searched, budget int) searchPin {
	made := func() searchPin {
		listing, form := r.listing(env, s, scope, budget)
		return searchPin{Description: searchDescription(len(scope.order), listing, form), Form: form, Groups: groups(scope.order)}
	}
	held := env.kept(KeptSearch, func() string {
		data, _ := json.Marshal(made())
		return string(data)
	})
	var pin searchPin
	if json.Unmarshal([]byte(held), &pin) != nil {
		pin = made()
	}
	return pin
}

// told compares the pinned tool_search listing groups against live deferred tools to populate Unlisted and Gone.
func (a *Assembly) told(pin searchPin, deferred []Def) {
	a.Form, a.Unlisted, a.Gone = pin.Form, nil, nil
	if pin.Form == toolsearch.None {
		return
	}
	live := groups(deferred)
	for _, label := range slices.Sorted(maps.Keys(live)) {
		if _, named := pin.Groups[label]; !named {
			a.Unlisted = append(a.Unlisted, fmt.Sprintf("%s (%d)", label, live[label]))
		}
	}
	for _, label := range slices.Sorted(maps.Keys(pin.Groups)) {
		if _, still := live[label]; !still {
			a.Gone = append(a.Gone, label)
		}
	}
}

// Refit reconciles assembly and env.search with a pinned list of request definitions (e.g., to preserve provider prompt caches).
// Offered tools omitted from definitions become deferred when bridge tools are present.
func (r *Registry) Refit(env *Env, assembly *Assembly, definitions []map[string]any) {
	root := r.root()
	known := map[string]Def{}
	var offered []Def
	for _, def := range slices.Concat(assembly.Defs, assembly.Deferred) {
		if _, seen := known[def.Name]; seen {
			continue
		}
		known[def.Name] = def
		if !toolsearch.Bridge(def.Name) {
			offered = append(offered, def)
		}
	}
	// Include profile-eligible tools outside the original assembly so pinned calls validate readiness at execution time.
	profile := env.Config.Profile()
	for _, def := range root.Tools() {
		if _, seen := known[def.Name]; !seen && def.Schema != nil && def.Handler != nil && (def.Profile == "" || def.Profile == profile) {
			def.carried = true
			// Skip preflight approval preparation when the tool is disallowed at call time.
			if prepare := def.Prepare; prepare != nil {
				lacking := def
				def.Prepare = func(ctx context.Context, call *Call) (Prepared, bool) {
					if call.Env != nil && call.Env.Config != nil && root.lacked(call.Env, lacking) != "" {
						return Prepared{}, false
					}
					return prepare(ctx, call)
				}
			}
			known[def.Name] = def
		}
	}
	defs := make([]Def, 0, len(definitions))
	kept := make([]map[string]any, 0, len(definitions))
	carried := map[string]bool{}
	for _, definition := range definitions {
		name := definitionName(definition)
		def, ok := known[name]
		if !ok || carried[name] {
			continue
		}
		carried[name] = true
		defs, kept = append(defs, def), append(kept, definition)
	}
	on := carried[SearchTool] && carried[DescribeTool] && carried[CallTool]
	var deferred []Def
	if on {
		for _, def := range offered {
			if !carried[def.Name] {
				deferred = append(deferred, def)
			}
		}
	}
	scope := &searched{host: root, env: *env, settings: assembly.Searching, on: on, order: deferred, deferred: map[string]Def{},
		listed: map[string]bool{}}
	scope.env.search = nil
	for _, def := range deferred {
		scope.deferred[def.Name] = def
	}
	for _, def := range defs {
		if !toolsearch.Bridge(def.Name) {
			scope.listed[def.Name] = true
		}
	}
	env.search = scope
	assembly.Defs, assembly.Definitions, assembly.Deferred = defs, kept, deferred
	assembly.On, assembly.Found, assembly.Tokens = on, len(deferred), 0
	if len(deferred) > 0 {
		assembly.Tokens = env.tokens("", Definitions(deferred, env))
	}
	if !on {
		assembly.Form, assembly.Unlisted, assembly.Gone = "", nil, nil
		return
	}
	assembly.Off, assembly.Muted = "", false
	assembly.told(root.keptSearch(env, assembly.Searching, scope, assembly.Budget), deferred)
}

// definitionName extracts function.name from a provider tool definition map.
func definitionName(definition map[string]any) string {
	function, _ := definition["function"].(map[string]any)
	name, _ := function["name"].(string)
	return name
}

// Permitted returns tools allowed by profile, surface bundle, and disabled settings without running runtime Check predicates.
func (r *Registry) Permitted(env *Env) []Def {
	root := r.root()
	off, profile := disabledSet(env.Config), env.Config.Profile()
	place := root.Select(env.Config, env.Platform)
	bridged := !root.bridgeOff(env.Config)
	var out []Def
	for _, def := range root.Tools() {
		switch {
		case def.Schema == nil || def.Handler == nil || off[def.Name] || def.Profile != "" && def.Profile != profile:
		case toolsearch.Bridge(def.Name):
			if bridged {
				out = append(out, def)
			}
		case place.Holds(def.Name):
			out = append(out, def)
		}
	}
	return out
}

// Reloader is implemented by registrants that support reloading profile tools from scratch (e.g., MCP servers).
type Reloader interface {
	// Reloads returns the reload counter for profile.
	Reloads(profile string) uint64
}

// Reloads returns the combined reload counter across all Reloader registrants for profile.
func (r *Registry) Reloads(profile string) uint64 {
	return r.root().reloads(profile)
}

// reloads sums Reloads across r and any nested registries.
func (r *Registry) reloads(profile string) uint64 {
	var n uint64
	for _, registrant := range r.registrants {
		switch at := registrant.(type) {
		case *Registry:
			n += at.reloads(profile)
		case Reloader:
			n += at.Reloads(profile)
		}
	}
	return n
}

// About summarizes tool search status in a short phrase.
func (a Assembly) About() string {
	switch {
	case a.Found == 0:
		return "All tools included directly."
	case a.On:
		return fmt.Sprintf("Indexes %s (~%s).", strs.Count(a.Found, "tool"), strs.Count(a.Tokens, "token"))
	}
	return a.Off
}

// Catalog returns a preview Assembly for cfg using the default context window estimate.
func (t *Tools) Catalog(cfg *config.Config) Assembly {
	env := &Env{Config: cfg}
	return t.Assemble(env, t.Offered(env))
}

// Find searches deferred tools for cfg across queries (clamped to settings limits; 0 uses default),
// returning per-query matches and total searchable tool count.
func (t *Tools) Find(cfg *config.Config, queries []string, limit int) ([][]toolsearch.Entry, int) {
	scope := t.reach(&Env{Config: cfg})
	if limit <= 0 {
		limit = scope.settings.Default
	}
	limit = min(limit, scope.settings.Most)
	catalog := scope.index()
	found := make([][]toolsearch.Entry, len(queries))
	for i, query := range queries {
		found[i] = catalog.Search(query, limit)
	}
	return found, catalog.Len()
}

// Note returns a model-facing notice about deferred tool groups missing from or removed since the cached tool_search listing.
func (a Assembly) Note() string {
	var parts []string
	if len(a.Unlisted) > 0 {
		parts = append(parts, fmt.Sprintf("[icebath note: %s also discovers tools from %s, which are omitted from its description listing.]",
			SearchTool, strings.Join(a.Unlisted, ", ")))
	}
	if len(a.Gone) > 0 {
		parts = append(parts, fmt.Sprintf("[icebath note: tools from %s in the %s listing are no longer available.]",
			strings.Join(a.Gone, ", "), SearchTool))
	}
	return strings.Join(parts, "\n")
}

// groups counts deferred tools by group label.
func groups(defs []Def) map[string]int {
	out := map[string]int{}
	for _, def := range defs {
		out[label(def)]++
	}
	return out
}

// label returns the display group for a deferred tool (MCP server name, toolset, or "other").
func label(def Def) string {
	return cmp.Or(def.MCP, def.Toolset, "other")
}

// bridgeOff reports whether any tool-search bridge tool is disabled for cfg's profile.
func (r *Registry) bridgeOff(cfg *config.Config) bool {
	off := disabledSet(cfg)
	return off[SearchTool] || off[DescribeTool] || off[CallTool]
}

// tokens counts tokens using Env.Count when available, falling back to an estimate.
func (e *Env) tokens(text string, definitions []map[string]any) int {
	if e.Count != nil {
		return e.Count(text, definitions)
	}
	var b strings.Builder
	b.WriteString(text)
	for _, definition := range definitions {
		data, _ := json.Marshal(definition)
		b.Write(data)
	}
	return toolsearch.Estimate(b.String())
}

// kept retrieves or computes a session-pinned value via Env.Keep, or computes it directly if Env.Keep is nil.
func (e *Env) kept(name string, make func() string) string {
	if e.Keep == nil {
		return make()
	}
	return e.Keep(name, make)
}

// listing formats the tool_search description listing and unavailable MCP servers within budget.
func (r *Registry) listing(env *Env, s Searching, scope *searched, budget int) (string, toolsearch.Form) {
	if s.Listing == toolsconfig.SearchOff {
		return "", toolsearch.None
	}
	byLabel := map[string]*toolsearch.Group{}
	var order []string
	for _, def := range scope.order {
		at := label(def)
		group, ok := byLabel[at]
		if !ok {
			group = &toolsearch.Group{Label: at}
			byLabel[at] = group
			order = append(order, at)
		}
		group.Tools = append(group.Tools, toolsearch.Listed{Name: def.Name, Summary: toolsearch.Short(describe(def, env), toolsearch.SummaryChars)})
	}
	listed := make([]toolsearch.Group, 0, len(order))
	for _, at := range order {
		listed = append(listed, *byLabel[at])
	}
	return toolsearch.Listing(listed, scope.unreachable(), budget, func(text string) int { return env.tokens(text, nil) },
		s.Listing == toolsconfig.SearchOn)
}

// describe returns the model-facing description string for def in env.
func describe(def Def, env *Env) string {
	description, _ := def.For(env)["description"].(string)
	return description
}

// searched holds the deferred-tool catalog and availability state for a session.
type searched struct {
	host     *Registry
	env      Env
	settings Searching
	on       bool
	// Deferred tools keyed by name, ordered deferred list, and directly listed tool names.
	deferred map[string]Def
	order    []Def
	listed   map[string]bool
	// Lazily constructed search index and unavailable MCP servers.
	once      sync.Once
	catalog   *toolsearch.Catalog
	unreached []toolsearch.Hidden
}

// Deferred reports whether tool name is deferred to tool_call in env.
func (e *Env) Deferred(name string) bool {
	return e.search != nil && e.search.found(name)
}

// found reports whether name is active in the deferred search set.
func (s *searched) found(name string) bool {
	_, ok := s.deferred[name]
	return s.on && ok
}

// made lazily builds the search catalog and unavailable MCP server list.
func (s *searched) made() {
	s.once.Do(func() {
		entries := make([]toolsearch.Entry, 0, len(s.order))
		for _, def := range s.order {
			schema := def.For(&s.env)
			description, _ := schema["description"].(string)
			parameters, _ := schema["parameters"].(map[string]any)
			properties, _ := parameters["properties"].(map[string]any)
			source := toolsearch.SourcePlugin
			if def.MCP != "" {
				source = toolsearch.SourceMCP
			}
			entries = append(entries, toolsearch.Entry{Name: def.Name, Description: description, Source: source, SourceName: def.Toolset,
				Label: label(def), Parameters: slices.Sorted(maps.Keys(properties)), Required: stringsOf(parameters["required"])})
		}
		s.catalog = toolsearch.NewCatalog(entries)
		s.unreached = s.host.unreachable(&s.env)
	})
}

// index returns the lazily built deferred-tool catalog.
func (s *searched) index() *toolsearch.Catalog {
	s.made()
	return s.catalog
}

// unreachable returns configured MCP servers with enabled tools that cannot currently run.
func (s *searched) unreachable() []toolsearch.Hidden {
	s.made()
	return s.unreached
}

// unreachable returns configured MCP servers for env's profile where no enabled tool passes readiness checks.
func (r *Registry) unreachable(env *Env) []toolsearch.Hidden {
	profile := env.Config.Profile()
	off := disabledSet(env.Config)
	byServer := map[string][]Def{}
	for _, def := range r.root().Tools() {
		if def.MCP != "" && (def.Profile == "" || def.Profile == profile) && !off[def.Name] {
			byServer[def.MCP] = append(byServer[def.MCP], def)
		}
	}
	checks := env.Fresh()
	var out []toolsearch.Hidden
	for _, server := range slices.Sorted(maps.Keys(byServer)) {
		defs := byServer[server]
		if slices.ContainsFunc(defs, func(def Def) bool { return Lacking(def, checks) == "" }) {
			continue
		}
		out = append(out, toolsearch.Hidden{Name: server, Tools: len(defs), Reason: strings.TrimSuffix(Lacking(defs[0], checks), ".")})
	}
	return out
}

// sources formats available tool groups and unavailable MCP servers for empty tool_search results.
func (s *searched) sources() []any {
	counts := map[string]int{}
	for _, entry := range s.index().Entries() {
		counts[entry.Label]++
	}
	type row struct {
		name  string
		value map[string]any
	}
	var rows []row
	for name, count := range counts {
		rows = append(rows, row{name, map[string]any{"name": name, "tool_count": count}})
	}
	for _, server := range s.unreachable() {
		rows = append(rows, row{server.Name, map[string]any{"name": server.Name, "tool_count": server.Tools, "unavailable": server.Reason}})
	}
	slices.SortStableFunc(rows, func(a, b row) int { return strings.Compare(a.name, b.name) })
	out := make([]any, len(rows))
	for i, r := range rows {
		out[i] = r.value
	}
	return out
}

// clipped truncates text to most runes with a trailing "..." so tool_search results stay compact;
// full descriptions are loaded via tool_describe.
func clipped(text string, most int) string {
	if utf8.RuneCountInString(text) <= most {
		return text
	}
	return string([]rune(text)[:most]) + "..."
}
