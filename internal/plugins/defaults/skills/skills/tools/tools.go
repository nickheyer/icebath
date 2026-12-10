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
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const toolset = "skills"

// Text of a repeated view a session already holds
const unchanged = "Skill content unchanged since it was loaded earlier in this conversation. Refer to the earlier skill_view result, which is still current and complete. (Re-issued after context compression, this returns the full content again.)"

// Views a session remembers, oldest dropped first
const remembered = 200

// Most sessions whose views are remembered at once, past which every session starts over and is served each view whole once more
const mostSessions = 1024

type registrant struct {
	skills *skills.Registry

	mu sync.Mutex
	// Digests of the views each session was served, by skill and file
	views map[string]*served
}

type served struct {
	order   []string
	digests map[string]string
}

func Register(registry *tools.Registry, skillset *skills.Registry) {
	registry.Register(&registrant{skills: skillset, views: map[string]*served{}})
}

func (r *registrant) Tools() []tools.Def {
	return []tools.Def{
		{
			Name:    skills.ListTool,
			Toolset: toolset,
			Title:   "List skills",
			About:   "List the skills the agent can load",
			Group:   "Skills",
			Icon:    tools.IconFind,
			Subject: "category",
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
			Name:    skills.ViewTool,
			Toolset: toolset,
			Title:   "Read skill",
			About:   "Load the instructions of a skill and its files",
			Group:   "Skills",
			Icon:    tools.IconRead,
			Subject: "name",
			Schema: tools.Schema("Load a skill's SKILL.md, or one of its linked references, templates or scripts. The first call returns SKILL.md plus a 'linked_files' dict; call again with file_path to read one.", []string{"name"}, map[string]any{
				"name":      tools.Property("string", "The skill name (use skills_list to see available skills). For plugin-provided skills, use the qualified form 'plugin:skill'."),
				"file_path": tools.Property("string", "OPTIONAL: Path to a linked file within the skill (e.g., 'references/api.md', 'templates/config.yaml', 'scripts/validate.py'). Omit to get the main SKILL.md content."),
			}),
			Handler:  r.view,
			Effect:   tools.ReadOnly,
			Parallel: true,
			Search:   tools.Listed,
			// The instructions and files of a skill are long text, so a cut keeps their start
			Preview: tools.Preview{Long: true},
			Summary: viewLine,
		},
		{
			Name:    skills.ManageTool,
			Toolset: toolset,
			Title:   "Change skill",
			About:   "Create, change or delete a skill",
			Group:   "Skills",
			Icon:    tools.IconEdit,
			Risks:   []string{skills.RiskWrite},
			Schema:  manageSchema(skills.IndexWidthDefault),
			// A profile at the default width keeps the schema above byte for byte
			Dynamic: func(env *tools.Env) map[string]any {
				if width := skills.IndexWidth(env.Config); width != skills.IndexWidthDefault {
					return manageSchema(width)
				}
				return nil
			},
			Handler: r.manage,
			Effect:  tools.Mutates,
			Search:  tools.Listed,
			// The agent's own skills
			Housekeeping: true,
			Summary:      manageLine,
		},
	}
}

// Line a pruned skills_list result is kept as: the category asked for, the skills listed and whether it failed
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

// Line a pruned skill_view result is kept as, with the note that the skill's text is gone and how to load it again for a skill it loaded.
// A result that is already such a line keeps the note it has or lacks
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

// Line a pruned skill_manage result is kept as: the first three operations of the call, or the one of an older call that names it on its
// own, and whether it failed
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

// Whether a skill_view result says it failed rather than loading the skill
func viewFailed(content string) bool {
	head, _, _ := strings.Cut(content, " (")
	return tools.SummaryFailure(content) != "" || strings.HasPrefix(content, "["+skills.ViewTool+"] ") && strings.Contains(head, " FAILED")
}

// Start of the skill safety rule a prune attaches to the line of a pruned result
const safetyRuleLead = "\n\n## Skill Safety Rule\n"

// The line a lean tail demotes an older tool result to
var demotedLine = regexp.MustCompile(`^\[[^\s\]]* output demoted at compaction: [\d,]+ chars preserved in session history\.`)

// Whether a result is already the line of a pruned result: a size line under 400 code points, or the line a lean tail demoted it to, each
// read without an attached skill safety rule
func summarized(content string) bool {
	s, _, _ := strings.Cut(content, safetyRuleLead)
	return strings.HasPrefix(s, "[") && (strings.Contains(s, " chars)") || strings.Contains(s, " chars result)")) && utf8.RuneCountInString(s) < 400 ||
		utf8.RuneCountInString(s) < 1_000 && demotedLine.MatchString(s)
}

// Scope of a call: the session's profile, folder and surface, its user asked for missing variables and approval
func (r *registrant) scope(call *tools.Call) *skills.Scope {
	env := call.Env
	s := r.skills.Scope(env.Config, env.Cwd)
	s.Platform, s.Session, s.Gate = env.Platform, call.SessionID, env.Gate
	if env.Clarify != nil {
		s.Ask = func(ctx context.Context, skill string, v skills.Variable) (string, error) {
			question := fmt.Sprintf("The %s skill needs %s. %s", skill, v.Name, v.Prompt)
			if v.For != "" {
				question += " (needed for " + v.For + ")"
			}
			if v.Help != "" {
				question += "\n" + v.Help
			}
			reply, err := env.Clarify(ctx, []tools.Question{{ID: v.Name, Text: question}})
			if err != nil {
				return "", err
			}
			answer := reply.Answers[v.Name]
			if reply.Outcome != tools.Submitted || len(answer) == 0 {
				return "", errors.New(cmp.Or(reply.Notice, "The user skipped it."))
			}
			return strings.TrimSpace(answer[0]), nil
		}
	}
	return s
}

// One listed skill
type listed struct {
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Category    *string `json:"category"`
}

func (r *registrant) list(ctx context.Context, call *tools.Call, args struct {
	Category string `json:"category"`
}) (string, error) {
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
	if notice := r.dedup(call.SessionID, name, file, result, text); notice != "" {
		return notice
	}
	resolved := cmp.Or(result.Text("name"), name)
	s.Viewed(ctx, resolved)
	s.Used(ctx, resolved)
	return text
}

// The unchanged notice when the session was served this very view before, otherwise records it
func (r *registrant) dedup(session, name, file string, result skills.Result, text string) string {
	needed, _ := result["setup_needed"].(bool)
	if session == "" || needed || result.Text("readiness_status") == skills.SetupNeeded {
		return ""
	}
	resolved := cmp.Or(result.Text("name"), name)
	key := resolved + "\x00" + file
	sum := sha256.Sum256([]byte(text))
	digest := hex.EncodeToString(sum[:])
	r.mu.Lock()
	defer r.mu.Unlock()
	views := r.views[session]
	if views == nil {
		if len(r.views) >= mostSessions {
			clear(r.views)
		}
		views = &served{digests: map[string]string{}}
		r.views[session] = views
	}
	if prior, ok := views.digests[key]; ok {
		if prior == digest {
			return tools.JSON(skills.Result{"success": true, "status": "unchanged", "name": resolved, "file": cmp.Or(file, "SKILL.md"), "dedup": true, "content_returned": false, "message": unchanged})
		}
		views.order = slices.DeleteFunc(views.order, func(k string) bool { return k == key })
	}
	views.digests[key] = digest
	views.order = append(views.order, key)
	for len(views.order) > remembered {
		delete(views.digests, views.order[0])
		views.order = views.order[1:]
	}
	return ""
}

// The session's context was compacted: the views it was served are no longer in the model's context, so none of them is answered with
// the unchanged notice again, as the notice itself promises. What the compaction of a session calls
func (r *registrant) Compacted(_ *config.Config, session string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.views, session)
}

func (r *registrant) manage(ctx context.Context, call *tools.Call) string {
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

// Operations of a skill_manage call, the one shape its schema offers: an operations list, each op naming its own skill
func parseOps(raw string) ([]skills.Op, error) {
	var call struct {
		Operations json.RawMessage `json:"operations"`
	}
	if err := json.Unmarshal([]byte(raw), &call); err != nil {
		return nil, fmt.Errorf("arguments are not a JSON object: %w", err)
	}
	var items []json.RawMessage
	if len(call.Operations) == 0 || string(call.Operations) == "null" || json.Unmarshal(call.Operations, &items) != nil || len(items) == 0 {
		return nil, errors.New(`skill_manage takes an operations array of one op or more, such as {"operations": [{"action": "patch", "name": ` +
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

// One operation, the i-th of the call, one that is not an object having no action, a field of the wrong kind refused by name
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

// Schema of skill_manage: only the operations list, each action its own shape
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
			"description": "Ordered ops; each names its target skill (lowercase, hyphens/underscores, max 64 chars). Each action is its own shape; another action's text slot is invalid.",
			"items":       items,
		},
	})
}

// The group of the skill tools, whose options are the area of skills
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: "Skills", Area: skillsconfig.Key, Order: 110}}
}
