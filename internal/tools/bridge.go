package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/tools/schema"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/toolsearch"
)

// The three tools of tool search as the tools host registers them, with a description of tool_search that names no session's tools: a
// request carries them only as its session's assembly makes them
type bridging struct {
	host *Registry
}

func (b bridging) Tools() []Def {
	return b.host.bridges(searchDescription(0, "", toolsearch.None), 5)
}

// Description of tool_search for that many tools found by search, with the listing of them in the form it took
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

// The three tools of tool search, tool_search with the description given and the number of matches a search returns when none is asked for
func (r *Registry) bridges(description string, limit int) []Def {
	return []Def{{
		Name: SearchTool, Toolset: SearchTool, Title: "Tool search", About: "Find the tools kept out of the agent's messages", Group: "Tool search",
		Icon: IconSearch, Search: Listed, Effect: ReadOnly, Parallel: true,
		Schema: Schema(description, []string{"queries"}, map[string]any{
			"queries": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
				"description": "One query per capability: service + action + object keywords (e.g. ['gmail send email', 'github create issue']), " +
					"never a question. Every word must match tool text. Searched in parallel."},
			"limit": Property("integer", fmt.Sprintf("Max matches per query (default %d).", limit)),
		}),
		Handler: r.searchTool,
	}, {
		Name: DescribeTool, Toolset: SearchTool, Title: "Tool schemas", About: "Read how to call tools found by search", Icon: IconRead,
		Search: Listed, Effect: ReadOnly, Parallel: true,
		Schema: Schema(fmt.Sprintf("Load the full JSON schemas for tools returned by `%s`. ", SearchTool)+
			fmt.Sprintf("Required before `%s` if a tool's parameters are unknown. ", CallTool)+
			"Batch every schema you need into one call.", []string{"names"}, map[string]any{
			"names": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
				"description": "Exact tool names (as returned by tool_search). A single string is accepted and treated as one name."},
		}),
		Handler: r.describeTool,
	}, {
		Name: CallTool, Toolset: SearchTool, Title: "Tool call", About: "Run tools found by search", Search: Listed,
		// A tool_call of several tools is stored under its own name with the result of each in it, so it stays whole. One of a single tool is
		// stored under that tool's name and is cut as that tool's results are
		Preview: Preview{Whole: true},
		// A person sees each tool it runs with the arguments that tool shows, so what a tool hides stays hidden behind tool search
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

// What tool search found for the session of the env: what its assembly found, otherwise what the tools the env is offered give
func (r *Registry) reach(env *Env) *searched {
	if env.search != nil {
		return env.search
	}
	fresh := *env
	root := r.root()
	root.Assemble(&fresh, root.Offered(&fresh))
	return fresh.search
}

// Answers a tool_search: for each query the names of the tools found, at most the limit asked for within its bounds, and once each the
// source, description and required arguments of every tool found. A query that found nothing is told the sources there are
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

// What a search result says of one tool it found: where it comes from, its description and the arguments a call must give
func record(entry toolsearch.Entry) *jsonx.Object {
	required := []any{}
	for _, name := range entry.Required {
		required = append(required, name)
	}
	return jsonx.NewObject("source", entry.Source, "source_name", entry.SourceName, "description", clipped(entry.Description, 500),
		"required", required)
}

// Answers a tool_describe: the description and parameters of each tool search finds that it names, why it can't for a tool the session
// reaches otherwise, and the names no tool has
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
			// The parameters as a request would send them, sanitized as every tool's are, so a call names the keys it was shown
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

// A list of texts the call's argument holds, a single text read as a list of one, blanks left out and repeats too when dedupe is set; else
// the error the model reads: none given, or more than most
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

// A result of the error the model reads, its text as it is
func refuse(text string) string {
	return JSON(map[string]string{"error": text})
}

// A result as JSON with its keys in the order they were set
func encoded(value any) string {
	data, err := jsonx.Encode(value)
	if err != nil {
		return ErrorResult(err)
	}
	return string(data)
}

// One tool a tool_call runs
type Bridged struct {
	Name string
	// The tool, and the arguments it is given as a JSON object coerced to its schema
	Def       Def
	Arguments string
	// Why it does not run, a result the model reads. Empty when it runs
	Refusal string
}

// What a tool_call of the session of the env runs, read from its arguments as the model wrote them: each tool it names with its arguments,
// or why that one does not run, checked against the tool's schema before it runs. Else why the call runs nothing, a result the model reads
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
		if probe := toolsearch.Validate(c.Name, parameters, inner.Args); probe != "" {
			out[i].Refusal, refused = probe, refused+1
			continue
		}
		out[i].Def, out[i].Arguments = def, inner.RawArgs
	}
	r.tell(Told{Tool: CallTool, Asked: len(calls), Unanswered: refused})
	return out, ""
}

// Runs each tool a tool_call names through the run given, as a call of it would run, under an id of its own, the results joined in order;
// the pictures and what is shown of each are the call's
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
		call.Uses(inner.DataUse...)
		if inner.Display != "" {
			shown = append(shown, inner.Display)
		}
	}
	call.Display = strings.Join(shown, "\n\n")
	return Joined(names, results)
}

// Id one tool of a tool_call runs under: the call's own for its only tool, the call's with the place of the tool after it otherwise
func EntryID(id string, at, of int) string {
	if of <= 1 || id == "" {
		return id
	}
	return id + "." + strconv.Itoa(at+1)
}

// Results of the tools one tool_call ran, in their order: the only result as it is, otherwise each under a line with its place and its tool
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

// The tool a call runs and the arguments it gives it, as a user is shown the call and the hooks hear of it: the one tool a tool_call
// runs and its arguments, any other call as it is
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

// The call as a user is shown it and hears of it: a tool_call of one tool as a call of that tool under the same id and uid, whose Shown
// is what the tool_call's own Shown gives that tool, any other as it is
func Shown(call *sessionsv1.ToolCall) *sessionsv1.ToolCall {
	name, arguments := Called(call.GetName(), call.GetArguments())
	if name == call.GetName() {
		return call
	}
	bridged := &sessionsv1.ToolCall{Id: call.GetId(), Name: name, Arguments: arguments, Uid: call.GetUid()}
	if shown := call.GetShown(); shown != "" {
		// The shown calls keep the form of the written ones and name the same tool; were they ever not to, nothing of the arguments shows
		bridged.Shown = "{}"
		if inner, args := Called(call.GetName(), shown); inner == name {
			bridged.Shown = args
		}
	}
	return bridged
}

// Why the session can't call the tool of the name directly, as the model reads it: one tool search finds, a tool of the search while it
// is off, one turned off, one that lacks what it needs, one the session is not offered. Empty for a name no tool has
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

// Why a tool the session reaches through tool_call is not one, as the model reads it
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

// Why a tool that exists is not the session's, as the model reads it: turned off for the profile, of another profile, lacking what it
// needs, or running code while the session is offered no tool that runs commands. Empty when none of those holds
func (r *Registry) lacked(env *Env, def Def) string {
	switch {
	case disabledSet(env.Config)[def.Name]:
		return fmt.Sprintf("'%s' is disabled in this session: it is turned off for this profile. The tool was NOT invoked. Don't retry it. If the "+
			"task needs it, ask the user to turn it on with /tools enable %s, otherwise continue without it.", def.Name, def.Name)
	case def.Profile != "" && def.Profile != env.Config.Profile():
		return unavailable(def.Name)
	}
	if why := Lacking(def, env.Fresh()); why != "" {
		return fmt.Sprintf("'%s' needs setup before it can run (toolset '%s'). The tool was NOT invoked. %s Ask the user to set it up, then retry.",
			def.Name, def.Toolset, why)
	}
	// A tool that runs code is held back while the session is offered no tool that runs commands, by its settings or by what offered it
	// its tools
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

// Why a tool the session is not offered can't be called, as the model reads it
func unavailable(name string) string {
	return fmt.Sprintf("'%s' is not available in this execution context. Don't retry it. State the assumption and proceed with the work.", name)
}

// What tool search did for a session, as the host tells it: tool_search with how many queries it asked and how many found nothing, or
// tool_call with how many tools it named and how many of them it refused
type Told struct {
	Tool              string
	Asked, Unanswered int
}

// Hands what tool search did to a function, such as the monitoring that counts searches, which the host tells as it happens
func (t *Tools) Telling(tell func(Told)) {
	t.telling.Store(&tell)
}

// Tells the function the host was handed what tool search did, when it was handed one
func (r *Registry) tell(told Told) {
	root := r.root()
	if root.host == nil {
		return
	}
	if tell := root.host.telling.Load(); tell != nil {
		(*tell)(told)
	}
}
