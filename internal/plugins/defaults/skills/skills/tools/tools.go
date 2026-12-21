package tools

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/skills"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const toolset = "skills"

// Notice returned when a session re-requests an unchanged skill view.
const unchanged = "Skill content unchanged since it was loaded earlier in this conversation. Refer to the earlier skill_view result, which is still current and complete. (Re-issued after context compression, this returns the full content again.)"

// Maximum skill views tracked per session before evicting the oldest entry.
const remembered = 200

// Maximum concurrent sessions tracked for deduplication before resetting the map.
const mostSessions = 1024

type registrant struct {
	skills *skills.Registry

	mu sync.Mutex
	// Served views keyed by session ID, then by skill and file path.
	views map[string]*served
}

type served struct {
	order []string
	seen  map[string]view
}

func Register(registry *tools.Registry, skillset *skills.Registry) {
	registry.Register(&registrant{skills: skillset, views: map[string]*served{}})
}

func (r *registrant) Tools() []tools.Def {
	return []tools.Def{
		{
			Name:     skills.ListTool,
			Toolset:  toolset,
			Title:    "List skills",
			About:    "List skills available to the agent",
			Group:    "Skills",
			Icon:     tools.IconFind,
			Subject:  "category",
			ViewKind: tools.ViewSearchResults,
			Schema: tools.Schema("List available skills (name + description). Use skill_view(name) to load full content.", []string{}, map[string]any{
				"category": tools.Property("string", "Optional category filter to narrow results"),
			}),
			Handler:  tools.Bind(r.list),
			Effect:   tools.ReadOnly,
			Parallel: true,
			Search:   tools.Listed,
			Summary:  listLine,
		},
		{
			Name:     skills.ViewTool,
			Toolset:  toolset,
			Title:    "Read skill",
			About:    "Load a skill's instructions and files",
			Group:    "Skills",
			Icon:     tools.IconRead,
			Subject:  "name",
			ViewKind: tools.ViewFileRead,
			Schema: tools.Schema("Load a skill's SKILL.md, or one of its linked references, templates or scripts. The first call returns SKILL.md plus a 'linked_files' dict; call again with file_path to read one.", []string{"name"}, map[string]any{
				"name":      tools.Property("string", "The skill name (use skills_list to see available skills). For plugin-provided skills, use the qualified form 'plugin:skill'."),
				"file_path": tools.Property("string", "OPTIONAL: Path to a linked file within the skill (e.g., 'references/api.md', 'templates/config.yaml', 'scripts/validate.py'). Omit to get the main SKILL.md content."),
			}),
			Handler:  r.view,
			Effect:   tools.ReadOnly,
			Parallel: true,
			Search:   tools.Listed,
			// A load can ask for a skill's missing secrets and saves the answers, then installs its dependencies and runs its inline shell, so
			// the handler starts once every answer is in, right before the first of those changes.
			Starts: true,
			Shell:  r.inline,
			// Mark long skill outputs so transcript previews truncate from the start.
			Preview: tools.Preview{Long: true},
			Summary: viewLine,
		},
		{
			Name:    skills.ManageTool,
			Toolset: toolset,
			Title:   "Change skill",
			About:   "Create, update, or delete a skill",
			Group:   "Skills",
			Icon:    tools.IconEdit,
			Risks:   []string{skills.RiskWrite},
			Schema:  manageSchema(skills.IndexWidthDefault),
			// Reuse the static schema when the profile uses the default description width.
			Dynamic: func(env *tools.Env) map[string]any {
				if width := skills.IndexWidth(env.Config); width != skills.IndexWidthDefault {
					return manageSchema(width)
				}
				return nil
			},
			// The handler answers a missing operations array with an example of its shape.
			Guides:      []string{"operations"},
			Handler:     r.manage,
			Effect:      tools.Mutates,
			WritesFiles: true,
			Search:      tools.Listed,
			// A write waits for its approval inside the skills scope, which starts the call once it is cleared and never for one staged or
			// denied.
			Starts: true,
			// Mark as housekeeping for agent-managed procedural memory.
			Housekeeping: true,
			Summary:      manageLine,
		},
	}
}

// listLine formats the pruned summary for a skills_list call.
func listLine(args map[string]any, content string, length, _ int) string {
	scope := ""
	if category := tools.SummaryText(args, "category", ""); category != "" {
		scope = " category=" + category
	}
	listed := ""
	var payload map[string]any
	if json.Unmarshal([]byte(content), &payload) == nil {
		switch count := payload["count"].(type) {
		case float64:
			listed = " " + strs.Count(int(count), "skill")
		case bool:
			listed = fmt.Sprintf(" %v skills", count)
		}
	}
	return "[" + skills.ListTool + "]" + scope + listed + tools.SummaryFailure(content) + " (" + strs.Thousands(length) + " chars)"
}

// viewLine formats the pruned summary for a skill_view result, appending a reload marker
// for successful loads while preserving existing marker state if already pruned.
func viewLine(args map[string]any, content string, length, _ int) string {
	skill := tools.SummaryText(args, "name", "?")
	failed := tools.SummaryFailure(content)
	if failed == "" && viewFailed(content) {
		failed = " FAILED"
	}
	keep := failed == ""
	if summarized(content) {
		keep = strings.Contains(content, contexts.SkillMarkerStart)
	}
	marker := ""
	if skill != "?" && keep {
		marker = " " + contexts.SkillPrunedMarker(skill)
	}
	return "[" + skills.ViewTool + "] name=" + skill + failed + " (" + strs.Thousands(length) + " chars)" + marker
}

// manageLine formats the pruned summary for a skill_manage call using up to three operations.
func manageLine(args map[string]any, content string, length, _ int) string {
	var summary string
	if ops, ok := args["operations"].([]any); ok && len(ops) > 0 {
		var rendered []string
		for _, raw := range ops {
			if op, ok := raw.(map[string]any); ok {
				rendered = append(rendered, tools.SummaryText(op, "action", "?")+" "+tools.SummaryText(op, "name", "?"))
			}
		}
		summary = "[" + skills.ManageTool + "] " + strings.Join(rendered[:min(3, len(rendered))], "; ")
		if len(ops) > 3 {
			summary += fmt.Sprintf(" (+%d more)", len(ops)-3)
		}
	} else {
		summary = "[" + skills.ManageTool + "] " + tools.SummaryText(args, "action", "?") + " " + tools.SummaryText(args, "name", "?")
	}
	return summary + tools.SummaryFailure(content) + " (" + strs.Thousands(length) + " chars)"
}

// viewFailed reports whether a summarized skill_view result indicates an error.
func viewFailed(content string) bool {
	head, _, _ := strings.Cut(content, " (")
	return tools.SummaryFailure(content) != "" || strings.HasPrefix(content, "["+skills.ViewTool+"] ") && strings.Contains(head, " FAILED")
}

// Heading prefix appended to pruned tool summaries for skill safety guidance.
const safetyRuleLead = "\n\n## Skill Safety Rule\n"

// Matches older tool outputs demoted during history compaction, compiled on first use.
var demotedLine = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^\[[^\s\]]* output demoted at compaction: [\d,]+ chars preserved in session history\.`)
})

// summarized reports whether content is already a compacted summary line (ignoring safety rules).
func summarized(content string) bool {
	s, _, _ := strings.Cut(content, safetyRuleLead)
	return strings.HasPrefix(s, "[") && (strings.Contains(s, " chars)") || strings.Contains(s, " chars result)")) && utf8.RuneCountInString(s) < 400 ||
		utf8.RuneCountInString(s) < 1_000 && demotedLine().MatchString(s)
}

// scope constructs a skills.Scope bound to the tool call's config, surface, session, and secret prompt.
// A local session with an interactive channel asks for missing skill secrets through it as masked questions. Delegated subagents
// never ask. A chat-platform session never asks in its chat, where a typed secret stays in the chat history, and like every other
// session it asks the profile's listening icebath apps instead.
func (r *registrant) scope(call *tools.Call) *skills.Scope {
	env := call.Env
	s := r.skills.Scope(env.Config, env.Cwd)
	s.Platform, s.Session, s.Gate, s.Start = env.Platform, call.SessionID, env.Gate, call.Starting
	s.Silent = env.Delegated != nil
	switch {
	case s.Silent:
	case env.Clarify == nil || env.Peer != nil:
		s.Ask = r.skills.AskListening(env.Config, call.SessionID)
	default:
		s.Ask = func(ctx context.Context, skill string, v skills.Variable) (string, error) {
			askCtx, cancel := context.WithTimeout(ctx, skills.SecretWait)
			reply, err := env.Clarify(askCtx, []tools.Question{{ID: v.Name, Text: skills.SecretQuestion(skill, v), Secret: true}})
			cancel()
			if err != nil {
				return "", err
			}
			if reply.Outcome == tools.Undelivered {
				return r.skills.AskListening(env.Config, call.SessionID)(ctx, skill, v)
			}
			answer := reply.Answers[v.Name]
			switch {
			case reply.Outcome == tools.TimedOut:
				return "", skills.ErrSecretTimedOut
			case reply.Outcome != tools.Submitted || len(answer) == 0 || strings.TrimSpace(answer[0]) == "":
				return "", skills.ErrSecretSkipped
			}
			return strings.TrimSpace(answer[0]), nil
		}
	}
	return s
}

// listed represents one skill entry in the skills_list response.
type listed struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Category    *string `json:"category"`
}

func (r *registrant) list(ctx context.Context, call *tools.Call, args struct {
	Category string `json:"category"`
}) (string, error) {
	if refusal := hostedRefusal(call.Env.Config, skills.ListTool); refusal != "" {
		return tools.JSON(skills.Result{"success": false, "error": refusal}), nil
	}
	s := r.scope(call)
	if err := s.Seed(ctx); err != nil {
		return "", err
	}
	var all []listed
	for _, e := range s.Loadable(false) {
		var category *string
		if e.Category != "" {
			category = &e.Category
		}
		all = append(all, listed{e.Load, e.Description, category})
	}
	disabled := s.Disabled()
	plugin := "plugin"
	for _, p := range s.Plugins() {
		if !disabled[p.Qualified()] && skills.Supported(p.Frontmatter) {
			all = append(all, listed{p.Qualified(), p.Description, &plugin})
		}
	}
	if len(all) == 0 {
		return tools.JSON(skills.Result{"success": true, "skills": []listed{}, "categories": []string{}, "message": "No skills found in skills/ directory."}), nil
	}
	if args.Category != "" {
		all = slices.DeleteFunc(all, func(l listed) bool { return l.Category == nil || *l.Category != args.Category })
	}
	slices.SortStableFunc(all, func(a, b listed) int {
		return cmp.Or(cmp.Compare(strs.Deref(a.Category), strs.Deref(b.Category)), cmp.Compare(a.Name, b.Name))
	})
	categories := []string{}
	for _, l := range all {
		if c := strs.Deref(l.Category); c != "" && !slices.Contains(categories, c) {
			categories = append(categories, c)
		}
	}
	slices.Sort(categories)
	if all == nil {
		all = []listed{}
	}
	return tools.JSON(skills.Result{"success": true, "skills": all, "categories": categories, "count": len(all), "hint": "Use skill_view(name) to see full content, tags, and linked files"}), nil
}

func (r *registrant) view(ctx context.Context, call *tools.Call) string {
	if refusal := hostedRefusal(call.Env.Config, skills.ViewTool); refusal != "" {
		return tools.JSON(skills.Result{"success": false, "error": refusal})
	}
	name, ok := call.Args["name"].(string)
	if !ok {
		return tools.JSON(skills.Result{"success": false, "error": "Skill name must be a string.", "hint": "Use a skill name or relative path within the skills directory."})
	}
	file, _ := call.Args["file_path"].(string)
	s := r.scope(call)
	if err := s.Seed(ctx); err != nil {
		return tools.ErrorResult(err)
	}
	result := s.View(ctx, name, file, true)
	if !result.OK() {
		return tools.JSON(result)
	}
	text := tools.JSON(result)
	// A background review never gets the unchanged notice: it must read the file itself before it may write, and its views stay out
	// of the session's record. A result the per-tool budget will spill is not recorded either, since the model only sees a preview.
	if !skills.Reviewing(ctx) && !r.spilled(call, text) {
		if notice := r.dedup(call.SessionID, call.ToolCallID, name, file, result, text); notice != "" {
			return notice
		}
	}
	resolved := cmp.Or(result.Text("name"), name)
	// A load that asked nothing and ran nothing starts here, right before its view and use are counted.
	call.Starting(ctx)
	s.Viewed(ctx, resolved)
	s.Used(ctx, resolved)
	return text
}

// inline reports whether a skill_view call runs inline shell snippets locally in the skill's directory during a full load.
func (r *registrant) inline(call *tools.Call) (string, string, bool) {
	name, _ := call.Args["name"].(string)
	if file, _ := call.Args["file_path"].(string); file != "" || name == "" || call.Env == nil || call.Env.Config == nil {
		return "", "", false
	}
	dir, ok := r.scope(call).Inline(name)
	return "", dir, ok
}

// spilled reports whether the session's per-tool result budget will replace text with a spill preview.
func (r *registrant) spilled(call *tools.Call, text string) bool {
	env := call.Env
	if env == nil || env.Config == nil {
		return false
	}
	threshold := tools.BudgetFor(env.Config, env.Window).Threshold(tools.Def{Name: skills.ViewTool})
	return threshold != tools.Unlimited && utf8.RuneCountInString(text) > threshold
}

// view records one served skill view: the digest of its result, the tool call that served it, and the result length.
type view struct {
	digest string
	call   string
	length int
}

// dedup returns an "unchanged" notice if session already loaded the identical view, or records the view served by call.
func (r *registrant) dedup(session, call, name, file string, result skills.Result, text string) string {
	needed, _ := result["setup_needed"].(bool)
	if session == "" || needed || result.Text("readiness_status") == skills.SetupNeeded {
		return ""
	}
	resolved := cmp.Or(result.Text("name"), name)
	key := resolved + "\x00" + file
	digest := digestOf(text)
	r.mu.Lock()
	defer r.mu.Unlock()
	views := r.views[session]
	if views == nil {
		if len(r.views) >= mostSessions {
			clear(r.views)
		}
		views = &served{seen: map[string]view{}}
		r.views[session] = views
	}
	if prior, ok := views.seen[key]; ok {
		if prior.digest == digest {
			return tools.JSON(skills.Result{"success": true, "status": "unchanged", "name": resolved, "file": cmp.Or(file, "SKILL.md"), "dedup": true, "content_returned": false, "message": unchanged})
		}
		views.order = slices.DeleteFunc(views.order, func(k string) bool { return k == key })
	}
	views.seen[key] = view{digest: digest, call: call, length: len(text)}
	views.order = append(views.order, key)
	for len(views.order) > remembered {
		delete(views.seen, views.order[0])
		views.order = views.order[1:]
	}
	return ""
}

// digestOf returns the hex SHA-256 digest of text.
func digestOf(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// Replaced forgets the skill view that call served in session unless delivered still begins with that whole result. A spill preview
// or reference stub put in its place leaves the model without the content a later unchanged notice would point at, while a notice
// appended after the whole result keeps it.
func (r *registrant) Replaced(_ *config.Config, session, call, delivered string) {
	if call == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	views := r.views[session]
	if views == nil {
		return
	}
	for key, v := range views.seen {
		if v.call != call {
			continue
		}
		if len(delivered) < v.length || digestOf(delivered[:v.length]) != v.digest {
			delete(views.seen, key)
			views.order = slices.DeleteFunc(views.order, func(k string) bool { return k == key })
		}
		return
	}
}

// hostedRefusal explains why a hosted agent cannot use tool, or returns "" when the profile runs on this computer.
func hostedRefusal(cfg *config.Config, tool string) string {
	if _, hosted := terminal.Hosted(cfg); !hosted {
		return ""
	}
	return tool + " is not available to a hosted agent because it uses this computer's skill files. A hosted agent's tools run only in " +
		"its own sandbox."
}

// Compacted clears cached view digests for session after context compaction so subsequent calls return full content.
func (r *registrant) Compacted(_ *config.Config, session string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.views, session)
}

func (r *registrant) manage(ctx context.Context, call *tools.Call) string {
	if refusal := hostedRefusal(call.Env.Config, skills.ManageTool); refusal != "" {
		return tools.JSON(skills.Result{"success": false, "error": refusal})
	}
	ops, err := parseOps(cmp.Or(call.RawArgs, "{}"))
	if err != nil {
		return tools.ErrorResult(err)
	}
	result, err := r.scope(call).Batch(ctx, ops)
	if err != nil {
		return tools.ErrorResult(fmt.Errorf("Tool execution failed: %w", err))
	}
	return tools.JSON(result)
}

// parseOps decodes the operations array from raw skill_manage JSON arguments.
func parseOps(raw string) ([]skills.Op, error) {
	var call struct {
		Operations json.RawMessage `json:"operations"`
	}
	if err := json.Unmarshal([]byte(raw), &call); err != nil {
		return nil, fmt.Errorf("arguments are not a JSON object: %w", err)
	}
	var items []json.RawMessage
	if len(call.Operations) == 0 || string(call.Operations) == "null" || json.Unmarshal(call.Operations, &items) != nil || len(items) == 0 {
		return nil, errors.New(`skill_manage requires a non-empty operations array, e.g. {"operations": [{"action": "patch", "name": ` +
			`"my-skill", "old_string": "...", "new_string": "..."}]}`)
	}
	ops := make([]skills.Op, len(items))
	for i, item := range items {
		op, err := parseOp(item, i)
		if err != nil {
			return nil, err
		}
		ops[i] = op
	}
	return ops, nil
}

// parseOp decodes operation i from raw JSON, normalizing loose replace_all values and rejecting mistyped text fields.
func parseOp(raw json.RawMessage, i int) (skills.Op, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return skills.Op{}, nil
	}
	var all any
	json.Unmarshal(fields["replace_all"], &all)
	delete(fields, "replace_all")
	cleaned, err := json.Marshal(fields)
	if err != nil {
		return skills.Op{}, err
	}
	var op skills.Op
	if err := json.Unmarshal(cleaned, &op); err != nil {
		if wrong, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
			return op, fmt.Errorf("Tool execution failed: TypeError: operations[%d].%s must be text, got %s", i, wrong.Field, wrong.Value)
		}
		return op, err
	}
	switch v := all.(type) {
	case bool:
		op.ReplaceAll = v
	case string:
		on, err := strconv.ParseBool(strings.TrimSpace(v))
		op.ReplaceAll = on || err != nil && v != ""
	case float64:
		op.ReplaceAll = v != 0
	}
	return op, nil
}

// manageSchema builds the JSON schema for skill_manage with per-action operation shapes.
func manageSchema(width int) map[string]any {
	text := func(description string) map[string]any { return tools.Property("string", description) }
	op := func(action string, properties map[string]any, required ...string) map[string]any {
		props := map[string]any{"name": map[string]any{"type": "string"}, "action": map[string]any{"type": "string", "enum": []string{action}}}
		for key, value := range properties {
			props[key] = value
		}
		return map[string]any{"type": "object", "additionalProperties": false, "properties": props, "required": append([]string{"name", "action"}, required...)}
	}
	items := map[string]any{"anyOf": []any{
		op("create", map[string]any{"content": text("Full SKILL.md text (YAML frontmatter + markdown body)."), "category": text("Optional category subdir (e.g. 'devops').")}, "content"),
		op("patch", map[string]any{
			"old_string":  text("Text to find (same matching semantics as the patch tool)."),
			"new_string":  text("Replacement; empty string deletes the match."),
			"replace_all": tools.Property("boolean", "Replace all occurrences (default false)."),
			"file_path":   text("Optional supporting file (write_file's shape); default SKILL.md."),
		}, "old_string", "new_string"),
		op("patch", map[string]any{"content": text("Full SKILL.md rewrite (REPLACES the whole file; last resort).")}, "content"),
		op("write_file", map[string]any{
			"file_path":    text("Path RELATIVE to the skill's own directory, e.g. 'references/api.md', with no leading slash and never absolute; first segment references/, templates/, scripts/, or assets/."),
			"file_content": text("Full text of the supporting file."),
		}, "file_path", "file_content"),
		op("remove_file", map[string]any{"file_path": text("Supporting file (write_file's shape).")}, "file_path"),
		op("delete", map[string]any{"absorbed_into": text("Curator consolidation only: umbrella skill that absorbed this one (must exist).")}),
	}}
	description := "Create, update or delete skills: your procedural memory for recurring tasks. The call is an operations array (a single edit is a list of one); it applies atomically, so any failure rolls every touched skill back. Ops: create (full SKILL.md; lands in the profile's skills directory or configured skills.create_dir; must precede that skill's other ops), patch (targeted old_string/new_string fix, preferred; content alone REPLACES the whole file, read it via skill_view() first), write_file/remove_file (supporting files), delete (sole op only). Existing skills are modified wherever they live. " +
		fmt.Sprintf("Description: max %d chars, 'Use when <trigger>. <behavior>.', never the category name (the index shows it). Write lessons, not logs: imperative rule + why, no PR numbers/dates/incident narration, one rule per lesson, references/ named by topic (extend before adding). skill_view() shows format conventions.", width)
	return tools.Schema(description, []string{"operations"}, map[string]any{
		"operations": map[string]any{
			"type":        "array",
			"description": "Ordered ops; each specifies its target skill (lowercase, hyphens/underscores, max 64 chars). Each action has its own shape; fields from another action are invalid.",
			"items":       items,
		},
	})
}

// Groups defines the Skills tool group metadata.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{
		Title: "Skills",
		Order: 110,
		Link: &tools.GroupLink{
			ConfigSection: skillsconfig.Key,
			Label:         "Skills",
			Guidance:      "Manage skills in /skills.",
			SlashCommand:  "skills",
		},
	}}
}
