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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/toolsearch"
)

// Names of the three tools that reach the tools found by search: tool_search finds them, tool_describe gives their schemas and tool_call
// runs them. No other tool may take them
const (
	SearchTool   = toolsearch.SearchTool
	DescribeTool = toolsearch.DescribeTool
	CallTool     = toolsearch.CallTool
)

// How a session with more tools than its requests should carry reaches a tool while tool search is on
type Reach int

const (
	// A tool search finds, as the tools of plugins and MCP servers are
	Found Reach = iota
	// Sent with every request, as the agent's own tools that most sessions use are
	Listed
	// One of the agent's own tools that most sessions never use, found by search
	Rare
)

// Tool search as the settings of a profile have it, every number within its bounds
type Searching struct {
	// When the search is used and when its listing is given: auto, on or off
	Enabled, Listing string
	// Percent of the context window the definitions of the tools found by search may take before auto turns the search on, which bounds
	// the listing too
	Share float64
	// Most tokens the listing takes, most tools one search returns and how many it returns when the agent asks for no number
	ListingTokens, Most, Default int
	// Tools the settings name to be found by search, and to be sent with every request
	Defer, Listed []string
}

// Tool search as the settings say, read the way a user may write them: yes, true and 1 for on, no, false and 0 for off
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

// One of auto, on and off a value says
func switched(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case toolsconfig.SearchOn, "true", "yes", "1":
		return toolsconfig.SearchOn
	case toolsconfig.SearchOff, "false", "no", "0":
		return toolsconfig.SearchOff
	}
	return toolsconfig.SearchAuto
}

// Whole number a value says, the fallback when it says none, within the bounds
func bounded(value any, fallback, least, most int) int {
	n, err := cast.ToIntE(value)
	if err != nil || value == nil {
		n = fallback
	}
	return min(max(n, least), most)
}

// Names with the space around them gone, those left blank dropped
func trimmed(names []string) []string {
	var out []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// Why tool search finds the tool rather than every request carrying it, in a user's words. Empty for a tool every request carries,
// as the three tools of the search themselves are
func (s Searching) Why(def Def) string {
	switch {
	case toolsearch.Bridge(def.Name), slices.Contains(s.Listed, def.Name):
		return ""
	case slices.Contains(s.Defer, def.Name):
		return "Named in the tools always found by search"
	case def.Search == Listed:
		return ""
	case def.Search == Rare:
		return "One of the agent's own tools that few sessions use"
	case def.MCP != "":
		return "A tool from the " + def.MCP + " MCP server"
	}
	return "Not one of the tools every session needs"
}

// Threshold returns the share's tokens in a context window of the given size, or in the default window (models.DefaultContext) when the
// window is not known.
func (s Searching) Threshold(window int) int {
	if window <= 0 {
		window = models.DefaultContext
	}
	return int(float64(window) * s.Share / 100)
}

// Most tokens the listing takes in a context window of that many tokens: the listing's own size, or the share when smaller
func (s Searching) Budget(window int) int {
	return max(min(s.ListingTokens, s.Threshold(window)), 0)
}

// Whether the search is on for tools found by search whose definitions take that many tokens of a window of that many
func (s Searching) On(found, tokens, window int) bool {
	switch {
	case found == 0, s.Enabled == toolsconfig.SearchOff:
		return false
	case s.Enabled == toolsconfig.SearchOn:
		return true
	}
	return tokens >= s.Threshold(window)
}

// What a request of a session carries of the tools it is offered
type Assembly struct {
	Searching Searching
	// Tools the request carries, in the order they are sent: those listed, then while tool search is on the three that reach the others,
	// and what the model is sent of them
	Defs        []Def
	Definitions []map[string]any
	// Tools found by search in place of being sent, none while tool search is off
	Deferred []Def
	// Tool search is on for the request. Why not when it is off though some tool would be found by search, and whether that is the tools of
	// the search turned off for the profile
	On    bool
	Off   string
	Muted bool
	// How many of the tools offered search would find, the tokens their definitions take, the tokens of the share of the window that
	// turns the search on, and the most tokens the listing may take
	Found, Tokens, Threshold, Budget int
	// How much of the tools found by search the description of tool_search names, as the session keeps it
	Form toolsearch.Form
	// Groups of tools search finds that the description the session keeps does not name, such as the tools of a server that came after,
	// and groups it names that search no longer finds, each with how many tools it has
	Unlisted, Gone []string
}

// Name the session keeps the description of tool_search under, which a pin of the session's tools keeps beside the bytes of tool_search
const KeptSearch = "tool_search"

// What the session keeps of the description of tool_search: the text, how much of the tools it names and the groups it names with how many
// tools each has
type searchPin struct {
	Description string          `json:"description"`
	Form        toolsearch.Form `json:"form"`
	Groups      map[string]int  `json:"groups"`
}

// What a request of the session of the env carries of the tools it is offered, the one way every request is made: while tool search is on
// for them, the tools it finds leave the request and tool_search, tool_describe and tool_call take their place. The description of
// tool_search is made once for the session and kept, so its requests carry the same tools until its prompt is built again and a provider's
// prompt cache holds. The search reads the live catalog. The env keeps what the three tools read of the session. A tool that runs code is
// held back while the assembler offers no tool that runs commands, whatever left it out, the env keeping why for a call of it
func (r *Registry) Assemble(env *Env, offered []Def) Assembly {
	root := r.root()
	offered = root.withhold(env, offered)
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
		out.On, out.Off, out.Muted = false, "The tools of tool search are turned off.", true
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

// What the session keeps of the description of tool_search, made the first time from the tools the scope has search find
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

// Fills in how much of the tools search finds the kept description of tool_search names, the groups of tools search finds that it does not
// name, and the groups it names that search finds no longer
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

// Fits the assembly to the definitions the session's requests carry in place of those it made, such as those a pin of the session's tools
// holds so a provider's prompt cache holds: the tools of the definitions in their order, a definition of a tool no registrant has left out.
// While the definitions carry the three tools of tool search, each tool the assembly offered that they leave out is found by search, and
// otherwise none is. What the three tools read of the session, and what the assembly tells of the search, follow the definitions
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
	// A tool the assembly did not offer is the one of the session's profile among those of the name, which runs only while the session may
	// use it
	profile := env.Config.Profile()
	for _, def := range root.Tools() {
		if _, seen := known[def.Name]; !seen && def.Schema != nil && def.Handler != nil && (def.Profile == "" || def.Profile == profile) {
			def.carried = true
			// Nothing is asked ahead for a call of it the session may not make, which is refused as it runs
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

// Name of the tool a definition is of, as the model is sent it
func definitionName(definition map[string]any) string {
	function, _ := definition["function"].(map[string]any)
	name, _ := function["name"].(string)
	return name
}

// Tools the settings of the session of the env let it be offered, whatever their checks say now: those of its profile its place gets that
// are set up and not turned off, and the three tools of tool search unless one of them is turned off. Those an assembly may carry or have
// search find for the session, in the order the registrants give them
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

// Registrant whose tools a person can load again from scratch for a profile, such as the MCP servers a profile connects
type Reloader interface {
	// Times the tools of the profile were loaded again from scratch
	Reloads(profile string) uint64
}

// Times the registrants loaded the tools of the profile again from scratch, together. A session of the profile takes the tools it is
// offered whole, with every byte a reload changed, once the count moved
func (r *Registry) Reloads(profile string) uint64 {
	return r.root().reloads(profile)
}

// Times the registrants of this registry and of those nested in it loaded the tools of the profile again from scratch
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

// About describes tool search status in a short phrase.
func (a Assembly) About() string {
	switch {
	case a.Found == 0:
		return "All tools included directly."
	case a.On:
		return fmt.Sprintf("Indexes %s (~%s).", strs.Count(a.Found, "tool"), strs.Count(a.Tokens, "token"))
	}
	return a.Off
}

// What a new session of the profile would be sent of its tools, as far as can be told where the context window of its model is not known
func (t *Tools) Catalog(cfg *config.Config) Assembly {
	env := &Env{Config: cfg}
	return t.Assemble(env, t.Offered(env))
}

// What tool search finds for each query among the tools of the profile it would find, whether it is on or not, at most the limit for each
// within the settings, their default for 0; and how many tools it looks through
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

// Note returns a one-time note for the model's next message about tool groups that the saved tool_search listing omits, and about listed
// groups that are gone. It is empty when the listing covers every group.
func (a Assembly) Note() string {
	var parts []string
	if len(a.Unlisted) > 0 {
		parts = append(parts, fmt.Sprintf("[icebath note: %s also finds tools from %s, which the listing in its description does not name.]",
			SearchTool, strings.Join(a.Unlisted, ", ")))
	}
	if len(a.Gone) > 0 {
		parts = append(parts, fmt.Sprintf("[icebath note: tools from %s in the %s listing can no longer be called.]",
			strings.Join(a.Gone, ", "), SearchTool))
	}
	return strings.Join(parts, "\n")
}

// How many tools each group a listing names has, by the word it is grouped under
func groups(defs []Def) map[string]int {
	out := map[string]int{}
	for _, def := range defs {
		out[label(def)]++
	}
	return out
}

// Word a tool found by search is grouped under: its MCP server, otherwise its toolset
func label(def Def) string {
	return cmp.Or(def.MCP, def.Toolset, "other")
}

// Whether a tool of the search is turned off for the profile, which turns the search off
func (r *Registry) bridgeOff(cfg *config.Config) bool {
	off := disabledSet(cfg)
	return off[SearchTool] || off[DescribeTool] || off[CallTool]
}

// Tokens of the text and of the definitions as the session counts them, estimated where it counts none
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

// Text the session keeps under the name, made the first time. Made each time where the session keeps nothing
func (e *Env) kept(name string, make func() string) string {
	if e.Keep == nil {
		return make()
	}
	return e.Keep(name, make)
}

// The listing of the tools search finds that fits the budget, with the servers set up for the profile whose tools can't run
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

// Description the model reads of a tool
func describe(def Def, env *Env) string {
	description, _ := def.For(env)["description"].(string)
	return description
}

// What tool search finds for one session, as its tools were assembled: the tools of the session it finds and those every request carries,
// with the catalog it searches made the first time it is searched
type searched struct {
	host     *Registry
	env      Env
	settings Searching
	on       bool
	// Tools of the session search finds by name, the same in the order they were offered, and the names of those every request carries
	deferred map[string]Def
	order    []Def
	listed   map[string]bool
	// Catalog of what search finds and the servers set up for the profile whose tools can't run, made once
	once      sync.Once
	catalog   *toolsearch.Catalog
	unreached []toolsearch.Hidden
}

// Whether tool search finds the tool of the name for the session of the env, so the session calls it through tool_call
func (e *Env) Deferred(name string) bool {
	return e.search != nil && e.search.found(name)
}

// Whether the session calls the tool of the name through tool_call
func (s *searched) found(name string) bool {
	_, ok := s.deferred[name]
	return s.on && ok
}

// The catalog search looks through and the servers it can't reach, made the first time either is asked for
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

// Catalog of the tools search finds
func (s *searched) index() *toolsearch.Catalog {
	s.made()
	return s.catalog
}

// Servers set up for the profile whose every tool that is on can't run now
func (s *searched) unreachable() []toolsearch.Hidden {
	s.made()
	return s.unreached
}

// Servers set up for the profile whose every tool that is on can't run now, each with how many tools it has and why, by name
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

// Rows of the sources search finds tools of, for a query that found nothing: each group with how many tools it has, and each server that
// can't be reached with why, by name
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

// clipped returns a text within so many characters, marked "..." where it was cut. Tool search lists many tools in one result inside the
// model's context, so each description keeps a budget there, and tool_describe gives a tool's full description.
func clipped(text string, most int) string {
	if utf8.RuneCountInString(text) <= most {
		return text
	}
	return string([]rune(text)[:most]) + "..."
}
