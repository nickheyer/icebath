package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/tools/schema"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/toolsearch"
)

// bridging registers the three tool-search bridge tools (tool_search, tool_describe, tool_call) with placeholder descriptions;
// per-session assembly replaces them with session-specific descriptions.
type bridging struct {
	host *Registry
}

func (b bridging) Tools() []Def {
	return b.host.bridges(searchDescription(0, "", toolsearch.None), 5)
}

// searchDescription builds the tool_search description for count deferred tools and the formatted listing.
func searchDescription(count int, listing string, form toolsearch.Form) string {
	description := "Search additional tools that are loaded on demand. "
	if count > 0 {
		description = fmt.Sprintf("Search %d additional tools that are loaded on demand. ", count)
	}
	description += "Send one keyword query per capability you need. Returns matching tool names " +
		fmt.Sprintf("and descriptions. Then `%s` loads schemas and `%s` ", DescribeTool, CallTool) +
		"invokes. Tools already in your tool list do not need a search."
	if listing == "" {
		return description
	}
	if form == toolsearch.Groups {
		return description + "\n\nThe servers below are connected and their tools ARE available " +
			"through this bridge. For any request in these domains, search " +
			"here FIRST. Do not claim the capability is unavailable and do " +
			"not substitute a generic tool (terminal/browser) without " +
			"searching.\n\n" + listing
	}
	description += "\n\nEvery tool listed below exists: never call it unavailable, and go straight to " +
		fmt.Sprintf("`%s` when you see the exact name.", DescribeTool)
	if form == toolsearch.Mixed {
		description += " For servers marked 'names not listed', the tools exist " +
			fmt.Sprintf("too. Find them with `%s` before ", SearchTool) +
			"concluding anything is missing."
	}
	return description + "\n\n" + listing
}

// bridges returns the three tool-search bridge Defs using the given tool_search description and default result limit.
func (r *Registry) bridges(description string, limit int) []Def {
	return []Def{{
		Name: SearchTool, Toolset: SearchTool, Title: "Tool search", About: "Search deferred tools not listed in the prompt", Group: "Tool search",
		Icon: IconSearch, ViewKind: ViewSearchResults, Search: Listed, Effect: ReadOnly, Parallel: true,
		Schema: Schema(description, []string{"queries"}, map[string]any{
			"queries": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
				"description": "One query per capability: service + action + object keywords (e.g. ['gmail send email', 'github create issue']), " +
					"never a question. Every word must match tool text. Searched in parallel."},
			"limit": Property("integer", fmt.Sprintf("Max matches per query (default %d).", limit)),
		}),
		Returns: searchReturns(),
		Handler: r.searchTool,
	}, {
		Name: DescribeTool, Toolset: SearchTool, Title: "Tool schemas", About: "Load schemas for tools found by search", Icon: IconRead,
		ViewKind: ViewFileRead, Search: Listed, Effect: ReadOnly, Parallel: true,
		Schema: Schema(fmt.Sprintf("Load the full JSON schemas for tools returned by `%s`. ", SearchTool)+
			fmt.Sprintf("Required before `%s` if a tool's parameters are unknown. ", CallTool)+
			"Batch every schema you need into one call.", []string{"names"}, map[string]any{
			"names": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
				"description": "Exact tool names (as returned by tool_search). A single string is accepted and treated as one name."},
		}),
		Returns: describeReturns(),
		Handler: r.describeTool,
	}, {
		Name: CallTool, Toolset: SearchTool, Title: "Tool call", About: "Run tools found by search", Search: Listed,
		// Batched tool_call entries are stored under tool_call with all results, while single-tool calls unwrap to that tool's name.
		Preview: Preview{Whole: true},
		// Mask sensitive arguments using the target tool's Shown function.
		Shown: r.shownCalls,
		Schema: Schema("Invoke deferred tools: `calls` is an array of {name, arguments}, one entry per "+
			"invocation (batch independent calls, and results come back in order). Arguments match "+
			fmt.Sprintf("the schema from `%s`. Approvals and hooks apply as usual.", DescribeTool), []string{"calls"}, map[string]any{
			"calls": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name":      Property("string", "Exact tool name to invoke."),
						"arguments": Property("object", "Arguments matching the tool schema."),
					},
					"required": []string{"name", "arguments"},
				},
				"description": "One or more independent deferred tool invocations.",
			},
		}),
		Handler: func(ctx context.Context, call *Call) string {
			return r.bridged(call, func(def Def, inner *Call) string { return r.Run(ctx, def, inner) })
		},
	}}
}

// reach returns the active search scope for env, assembling it from offered tools if not yet populated.
func (r *Registry) reach(env *Env) *searched {
	if env.search != nil {
		return env.search
	}
	fresh := *env
	root := r.root()
	root.Assemble(&fresh, root.Offered(&fresh))
	return fresh.search
}

// searchTool handles tool_search requests, returning matching tool names, metadata, and available sources for empty queries.
func (r *Registry) searchTool(_ context.Context, call *Call) string {
	scope := r.reach(call.Env)
	queries, refusal := texts(call.Args, "queries", false, toolsearch.MostQueries, "Retry with fewer, more targeted queries.")
	if refusal != "" {
		return refusal
	}
	limit := scope.settings.Default
	if raw, ok := call.Args["limit"]; ok && raw != nil {
		limit = bounded(raw, scope.settings.Default, 1, scope.settings.Most)
	}
	catalog := scope.index()
	results := make([]any, 0, len(queries))
	records := jsonx.NewObject()
	asked := make([]any, len(queries))
	unanswered := 0
	for i, query := range queries {
		asked[i] = query
		matches := []any{}
		for _, hit := range catalog.Search(query, limit) {
			if _, seen := records.Get(hit.Name); !seen {
				records.Set(hit.Name, record(hit))
			}
			matches = append(matches, hit.Name)
		}
		group := jsonx.NewObject("query", query, "matches", matches)
		if len(matches) == 0 {
			unanswered++
			if sources := scope.sources(); len(sources) > 0 {
				group.Set("available_sources", sources)
				group.Set("hint", "This query did not return any lexical matches, but the sources above "+
					"are connected and their tools remain available. Retry "+
					"tool_search with the service name plus a concrete action or "+
					"object before concluding the capability is unavailable.")
			}
		}
		results = append(results, group)
	}
	r.tell(Told{Tool: SearchTool, Asked: len(queries), Unanswered: unanswered})
	return encoded(jsonx.NewObject("queries", asked, "total_available", catalog.Len(), "results", results, "tools", records))
}

// Most required argument names a search record lists, and the longest name it keeps whole.
const (
	recordRequired     = 32
	recordRequiredName = 64
)

// record builds the search summary entry for a matched tool. Its required names let the model attempt a trivial call without loading
// the schema, bounded so a malformed server schema cannot flood the result.
func record(entry toolsearch.Entry) *jsonx.Object {
	required := []any{}
	for _, name := range entry.Required[:min(len(entry.Required), recordRequired)] {
		required = append(required, strs.Head(name, recordRequiredName))
	}
	return jsonx.NewObject("source", entry.Source, "source_name", entry.SourceName, "description", clipped(entry.Description, 500),
		"required", required)
}

// searchReturns is the shape of a tool_search result: the queries, how many tools are searchable, the names each query matched, and
// a summary of every matched tool by name.
func searchReturns() map[string]any {
	names := map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	return Returned("What tool_search found.", []string{"queries", "total_available", "results", "tools"}, map[string]any{
		"queries":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "The queries searched."},
		"total_available": Property("integer", "Number of tools that can be searched."),
		"results": map[string]any{"type": "array", "description": "One entry per query, in the order of the queries.",
			"items": Returned("", []string{"query", "matches"}, map[string]any{
				"query":             Property("string", "The query."),
				"matches":           map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Names of the tools it matched, best first."},
				"available_sources": map[string]any{"type": "array", "description": "Connected sources whose tools stay available when the query matched nothing."},
				"hint":              Property("string", "What to try when the query matched nothing."),
			})},
		"tools": map[string]any{"type": "object", "description": "Every matched tool by name.", "additionalProperties": Returned("",
			[]string{"source", "source_name", "description", "required"}, map[string]any{
				"source":      Property("string", "Kind of source the tool comes from."),
				"source_name": Property("string", "Name of that source, such as the MCP server."),
				"description": Property("string", "Beginning of the tool's description."),
				"required":    names,
			})},
	})
}

// describeReturns is the shape of a tool_describe result: the description and parameters of every tool found, the names not found,
// and why a known tool could not be described.
func describeReturns() map[string]any {
	return Returned("What tool_describe loaded.", []string{"tools"}, map[string]any{
		"tools": map[string]any{"type": "object", "description": "Each described tool by name.", "additionalProperties": Returned("",
			[]string{"description", "parameters"}, map[string]any{
				"description": Property("string", "Model-facing description of the tool."),
				"parameters":  Property("object", "JSON Schema of the tool's arguments."),
			})},
		"not_found": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Names of no available tool."},
		"hint":      Property("string", "What to do about the names not found."),
		"errors":    map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Why each named tool that exists could not be described."},
	})
}

// describeTool handles tool_describe requests, returning sanitized descriptions and parameter schemas for deferred tools.
func (r *Registry) describeTool(_ context.Context, call *Call) string {
	scope := r.reach(call.Env)
	names, refusal := texts(call.Args, "names", true, toolsearch.MostNames, "Retry with fewer names per call.")
	if refusal != "" {
		return refusal
	}
	described, errs := jsonx.NewObject(), jsonx.NewObject()
	var missing []any
	for _, name := range names {
		if scope.found(name) {
			// Sanitize parameters to match the definitions sent to the model.
			function := scope.deferred[name].For(call.Env)
			description, _ := function["description"].(string)
			parameters := schema.Make(function["parameters"]).Parameters
			described.Set(name, jsonx.NewObject("description", description, "parameters", parameters))
			continue
		}
		if _, known := r.Def(name); known || scope.listed[name] {
			errs.Set(name, r.unbridged(call.Env, scope, name))
			continue
		}
		missing = append(missing, name)
	}
	result := jsonx.NewObject("tools", described)
	if len(missing) > 0 {
		result.Set("not_found", missing)
		result.Set("hint", "Names in not_found are not currently available. Re-run tool_search to refresh.")
	}
	if errs.Len() > 0 {
		result.Set("errors", errs)
	}
	return encoded(result)
}

// texts extracts a non-empty list of trimmed strings (up to most items) from args[key], accepting a single string or slice.
func texts(args map[string]any, key string, dedupe bool, most int, hint string) ([]string, string) {
	var raw []any
	switch value := args[key].(type) {
	case string:
		raw = []any{value}
	case []any:
		raw = value
	case []string:
		for _, item := range value {
			raw = append(raw, item)
		}
	default:
		return nil, refuse(key + " is required and must be an array of strings")
	}
	var out []string
	for _, item := range raw {
		text := ""
		if item != nil {
			text = strings.TrimSpace(fmt.Sprint(item))
		}
		if text == "" || dedupe && slices.Contains(out, text) {
			continue
		}
		out = append(out, text)
	}
	if len(out) == 0 {
		return nil, refuse(key + " is required and must contain at least one non-empty string")
	}
	if len(out) > most {
		return nil, refuse(fmt.Sprintf("too many %s: %d > max %d. %s", key, len(out), most, hint))
	}
	return out, ""
}

// refuse returns a JSON error payload for a bridged tool validation failure.
func refuse(text string) string {
	return JSON(map[string]string{"error": text})
}

// encoded marshals value to JSON while preserving key insertion order.
func encoded(value any) string {
	data, err := jsonx.Encode(value)
	if err != nil {
		return ErrorResult(err)
	}
	return string(data)
}

// Bridged represents one resolved entry inside a tool_call invocation.
type Bridged struct {
	Name string
	// Target tool definition and coerced JSON argument string.
	Def       Def
	Arguments string
	// Error JSON payload if this entry cannot run, or "" if valid.
	Refusal string
}

// Bridged parses and validates tool_call arguments against the active deferred tools in env.
// Returns either the per-entry resolutions or a top-level JSON error payload.
func (r *Registry) Bridged(env *Env, arguments string) ([]Bridged, string) {
	calls, refusal := toolsearch.Calls(cmp.Or(strings.TrimSpace(arguments), "{}"))
	if refusal == "" && len(calls) > toolsearch.MostCalls {
		refusal = fmt.Sprintf("tool_call takes at most %d entries, and you sent %d. Retry with the first %d, then issue the remaining %d as "+
			"further tool_call invocations.", toolsearch.MostCalls, len(calls), toolsearch.MostCalls, len(calls)-toolsearch.MostCalls)
	}
	if refusal != "" {
		r.tell(Told{Tool: CallTool, Asked: 1, Unanswered: 1})
		return nil, refuse(refusal)
	}
	scope := r.reach(env)
	out := make([]Bridged, len(calls))
	refused := 0
	for i, c := range calls {
		out[i] = Bridged{Name: c.Name, Arguments: c.Arguments}
		if !scope.found(c.Name) {
			out[i].Refusal, refused = refuse(r.unbridged(env, scope, c.Name)), refused+1
			continue
		}
		def := scope.deferred[c.Name]
		inner := &Call{Name: c.Name, RawArgs: c.Arguments, Env: env}
		if err := json.Unmarshal([]byte(c.Arguments), &inner.Args); err != nil {
			out[i].Refusal, refused = ErrorResult(fmt.Errorf("arguments are not a JSON object: %w", err)), refused+1
			continue
		}
		parameters, _ := def.For(env)["parameters"].(map[string]any)
		if err := coerce(inner, parameters); err != nil {
			out[i].Refusal, refused = ErrorResult(err), refused+1
			continue
		}
		// A built-in tool's own maximums and list-length limits stay with its handler, as on a direct call.
		var own map[string]any
		if def.builtin() {
			own, _ = def.Schema["parameters"].(map[string]any)
		}
		if probe := toolsearch.ValidateOwn(c.Name, parameters, own, inner.Args); probe != "" {
			out[i].Refusal, refused = probe, refused+1
			continue
		}
		out[i].Def, out[i].Arguments = def, inner.RawArgs
	}
	r.tell(Told{Tool: CallTool, Asked: len(calls), Unanswered: refused})
	return out, ""
}

// bridged executes each valid entry in a tool_call via run and aggregates outputs, media, data use, and display text.
func (r *Registry) bridged(call *Call, run func(def Def, inner *Call) string) string {
	raw := call.RawArgs
	if raw == "" && call.Args != nil {
		data, _ := json.Marshal(call.Args)
		raw = string(data)
	}
	entries, refusal := r.Bridged(call.Env, raw)
	if refusal != "" {
		return refusal
	}
	names, results := make([]string, len(entries)), make([]string, len(entries))
	var shown []string
	for i, entry := range entries {
		names[i] = entry.Name
		if entry.Refusal != "" {
			results[i] = entry.Refusal
			continue
		}
		inner := &Call{Name: entry.Name, RawArgs: entry.Arguments, ToolCallID: EntryID(call.ToolCallID, i, len(entries)), SessionID: call.SessionID,
			Env: call.Env, Progress: call.Progress}
		results[i] = run(entry.Def, inner)
		call.Media = append(call.Media, inner.Media...)
		call.Made, call.Voice = append(call.Made, inner.Made...), call.Voice || inner.Voice
		call.Uses(inner.DataUse...)
		if inner.Display != "" {
			shown = append(shown, inner.Display)
		}
	}
	call.Display = strings.Join(shown, "\n\n")
	return Joined(names, results)
}

// EntryID derives the sub-call ID for entry at in a batch of size total; single-entry batches reuse id unchanged.
func EntryID(id string, at, of int) string {
	if of <= 1 || id == "" {
		return id
	}
	return id + "." + strconv.Itoa(at+1)
}

// Joined formats ordered tool_call results; single-entry batches return the result directly, and multi-entry batches add [i/N] headers.
func Joined(names, results []string) string {
	if len(results) == 1 {
		return results[0]
	}
	var b strings.Builder
	for i, result := range results {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "[%d/%d] %s\n%s", i+1, len(results), names[i], result)
	}
	return b.String()
}

// Called unwraps a single-entry tool_call into its target tool name and arguments for display and hooks; other calls are returned unchanged.
func Called(name, arguments string) (string, string) {
	if name != CallTool {
		return name, arguments
	}
	calls, refusal := toolsearch.Calls(cmp.Or(strings.TrimSpace(arguments), "{}"))
	if refusal != "" || len(calls) != 1 {
		return name, arguments
	}
	return calls[0].Name, calls[0].Arguments
}

// Shown unwraps a single-entry tool_call into the target ToolCall (preserving ID, UID, Labels, and redacted Shown arguments).
func Shown(call *sessionsv1.ToolCall) *sessionsv1.ToolCall {
	name, arguments := Called(call.GetName(), call.GetArguments())
	if name == call.GetName() {
		return call
	}
	bridged := &sessionsv1.ToolCall{Id: call.GetId(), Name: name, Arguments: arguments, Uid: call.GetUid(), Labels: call.GetLabels()}
	if shown := call.GetShown(); shown != "" {
		// Fall back to empty arguments if the redacted payload changed tool names unexpectedly.
		bridged.Shown = "{}"
		if inner, args := Called(call.GetName(), shown); inner == name {
			bridged.Shown = args
		}
	}
	return bridged
}

// Unoffered returns a model-facing explanation if name is registered but cannot be called directly in env, or "" if unknown.
func (r *Registry) Unoffered(env *Env, name string) string {
	if scope := env.search; scope != nil && scope.found(name) {
		return fmt.Sprintf("'%s' is a deferred tool: its schema is not loaded, so it cannot be called directly. The tool was NOT invoked. ", name) +
			fmt.Sprintf(`Load its schema with %s {"names": ["%s"]}, then invoke it with %s {"calls": [{"name": "%s", "arguments": {...}}]}.`,
				DescribeTool, name, CallTool, name)
	}
	if toolsearch.Bridge(name) {
		return fmt.Sprintf("'%s' is not available: tool search is off in this session, so every tool you can call is in your tool list. "+
			"The tool was NOT invoked. Don't retry it.", name)
	}
	def, ok := r.Def(name)
	if !ok {
		return ""
	}
	if reason := r.lacked(env, def); reason != "" {
		return reason
	}
	return unavailable(name)
}

// unbridged explains why a tool cannot be invoked via tool_call.
func (r *Registry) unbridged(env *Env, scope *searched, name string) string {
	if _, deferred := scope.deferred[name]; scope.listed[name] || deferred && !scope.on {
		return fmt.Sprintf("'%s' is a directly-listed tool, not a deferred one. Call it directly instead of via %s.", name, CallTool)
	}
	if def, ok := r.Def(name); ok {
		if reason := r.lacked(env, def); reason != "" {
			return reason
		}
		return fmt.Sprintf("'%s' is not available in this session. Use %s to find tools you can call.", name, SearchTool)
	}
	var candidates []string
	for _, def := range r.root().Tools() {
		if strings.HasSuffix(def.Name, "__"+name) && !slices.Contains(candidates, def.Name) {
			candidates = append(candidates, "'"+def.Name+"'")
		}
	}
	slices.Sort(candidates)
	hint := " Use " + SearchTool + " to find the exact name."
	if len(candidates) > 0 {
		hint = " Did you mean " + strings.Join(candidates, ", ") + "?"
	}
	return fmt.Sprintf("'%s' is not a known tool name. Deferred tools must be invoked through %s by the exact name %s returns "+
		"(e.g. mcp__<server>__{tool}).%s", name, CallTool, SearchTool, hint)
}

// lacked returns a model-facing reason why def cannot run in env (disabled, wrong profile, missing setup, or withheld code execution), or "".
func (r *Registry) lacked(env *Env, def Def) string {
	switch {
	case disabledSet(env.Config)[def.Name]:
		return fmt.Sprintf("'%s' is disabled in this session: it is turned off for this profile. The tool was NOT invoked. Don't retry it. If the "+
			"task needs it, ask the user to turn it on with /tools enable %s, otherwise continue without it.", def.Name, def.Name)
	case def.Profile != "" && def.Profile != env.Config.Profile():
		return unavailable(def.Name)
	case env.Hosted() && !def.Sandboxed:
		return r.hostedRefusal(def.Name)
	}
	if why := Lacking(def, env.Fresh()); why != "" {
		return fmt.Sprintf("'%s' needs setup before it can run (toolset '%s'). The tool was NOT invoked. %s Ask the user to set it up, then retry.",
			def.Name, def.Toolset, why)
	}
	// Code-execution tools are withheld when the session has no command-execution tool available.
	if def.Runs == RunsCode {
		if said := env.withheld[def.Name]; said != "" {
			return said
		}
		if why, shut := r.unrun(env.Fresh()); shut {
			return why.Model(def.Name)
		}
	}
	return ""
}

// unavailable returns a generic model-facing refusal for tools outside the current execution context.
func unavailable(name string) string {
	return fmt.Sprintf("'%s' is not available in this execution context. Don't retry it. State the assumption and proceed with the work.", name)
}

// Told reports tool_search query counts or tool_call invocation counts to the host monitoring callback.
type Told struct {
	Tool              string
	Asked, Unanswered int
}

// Telling registers a callback to receive tool-search and tool-call usage events.
func (t *Tools) Telling(tell func(Told)) {
	t.telling.Store(&tell)
}

// tell emits a Told event if a monitoring callback is registered on the root host.
func (r *Registry) tell(told Told) {
	root := r.root()
	if root.host == nil {
		return
	}
	if tell := root.host.telling.Load(); tell != nil {
		(*tell)(told)
	}
}
