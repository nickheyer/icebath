package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	Name    = "todo_list"
	toolset = "todo"
	// contentChars caps each item's description to keep repeated full-list tool results within context budget.
	contentChars = 4000
	cutMark      = "... [truncated]"
	// maxItems caps total items per list; writes exceeding it fail instead of dropping items.
	maxItems = 256
	// resultChars caps serialized tool output and stored result lookup size.
	resultChars = 512_000
)

// Valid item statuses counted in Summary.
var statuses = []string{"pending", "in_progress", "completed", "cancelled"}

type Item struct {
	ID      string `json:"id"`
	Content string `json:"content"`
	Status  string `json:"status"`
	// Optional parent item ID for nested subtasks.
	Parent string `json:"parent,omitempty"`
}

// Result is the JSON payload returned by every todo_list call.
type Result struct {
	Todos    []Item  `json:"todos"`
	Revision int     `json:"revision"`
	Summary  Summary `json:"summary"`
}

type Summary struct {
	Total      int `json:"total"`
	Pending    int `json:"pending"`
	InProgress int `json:"in_progress"`
	Completed  int `json:"completed"`
	Cancelled  int `json:"cancelled"`
}

type registrant struct {
	config   *config.Config
	sessions *sessions.Registry
}

func Register(registry *tools.Registry, cfg *config.Config, stores *sessions.Registry) {
	registry.Register(registrant{config: cfg, sessions: stores})
}

func (r registrant) Tools() []tools.Def {
	return []tools.Def{{
		Name:       Name,
		Toolset:    toolset,
		Title:      "Tasks",
		About:      "Keep a to-do list for a task with many steps",
		Group:      "Planning",
		Icon:       tools.IconPlan,
		ViewKind:   tools.ViewTaskList,
		LatestOnly: true,
		Schema: tools.Schema(
			"Track a task list for multi-step work (3+ steps). Use for complex tasks with 3+ steps or when the user provides multiple tasks. "+
				"For 'all N items' tasks, enumerate every instance as its own checklist item so none are silently dropped. "+
				"Call with no parameters to read the current list.\n"+
				"List order is priority. Only ONE item in_progress at a time. Break large phases into subtasks via parent. "+
				"Mark an item completed only after the work is verified done, never based on intent. "+
				"If something fails, cancel it and add a revised item. Always returns the full current list.",
			[]string{},
			map[string]any{
				"todos": map[string]any{
					"type":        "array",
					"description": "Task items to write.",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"id":      map[string]any{"type": "string"},
							"content": tools.Property("string", "Task description"),
							"status":  map[string]any{"type": "string", "enum": statuses},
							"parent":  tools.Property("string", "Optional parent item id, making this a nested subtask. Omit for top-level."),
						},
						"required": []string{"id", "content", "status"},
					},
				},
				"merge": map[string]any{
					"type":        "boolean",
					"description": "true: update existing items by id, add new ones. false (default): replace the entire list with a fresh plan.",
					"default":     false,
				},
			},
		),
		Handler:        r.handle,
		Returns:        tools.Shape(Result{}),
		MaxResultChars: resultChars,
		Effect:         tools.Mutates,
		Search:         tools.Rare,
		Housekeeping:   true,
		Tasks:          true,
		// Never truncate results so the UI renders the full checklist card.
		Preview: tools.Preview{Whole: true},
		Summary: func(map[string]any, string, int, int) string { return "[todo] updated task list" },
	}}
}

// handle reads or updates the session's task list.
func (r registrant) handle(ctx context.Context, call *tools.Call) string {
	var args struct {
		Todos json.RawMessage `json:"todos"`
		Merge bool            `json:"merge"`
	}
	if err := json.Unmarshal([]byte(cmp.Or(call.RawArgs, "{}")), &args); err != nil {
		return tools.ErrorResult(err)
	}
	items, revision, err := r.current(ctx, call.Env, call.SessionID)
	if err != nil {
		return tools.ErrorResult(err)
	}
	if raw := bytes.TrimSpace(args.Todos); len(raw) > 0 && string(raw) != "null" {
		todos, err := decode(raw)
		if err != nil {
			return tools.ErrorResult(err)
		}
		written, err := write(items, todos, args.Merge)
		if err != nil {
			return tools.ErrorResult(err)
		}
		if !slices.Equal(written, items) {
			revision++
		}
		items = written
	}
	result := Result{Todos: items, Revision: revision, Summary: Summary{Total: len(items)}}
	for _, item := range items {
		switch item.Status {
		case "pending":
			result.Summary.Pending++
		case "in_progress":
			result.Summary.InProgress++
		case "completed":
			result.Summary.Completed++
		case "cancelled":
			result.Summary.Cancelled++
		}
	}
	if result.Todos == nil {
		result.Todos = []Item{}
	}
	text, err := json.Marshal(result)
	if err != nil {
		return tools.ErrorResult(err)
	}
	return string(text)
}

// decode parses the raw todos JSON array while preserving json.Number values.
func decode(raw json.RawMessage) ([]any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	list, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("todos must be a list, got %s", kind(value))
	}
	return list, nil
}

func kind(value any) string {
	switch value.(type) {
	case map[string]any:
		return "an object"
	case string:
		return "a string"
	case json.Number:
		return "a number"
	case bool:
		return "true or false"
	}
	return "nothing"
}

// current loads the latest valid task list and revision from the session's tool result history.
func (r registrant) current(ctx context.Context, env *tools.Env, session string) ([]Item, int, error) {
	cfg := r.config
	if env != nil && env.Config != nil {
		cfg = env.Config
	}
	store, err := r.sessions.Of(cfg)
	if err != nil {
		return nil, 0, err
	}
	text, found, err := store.LatestResult(ctx, session, Name, resultChars, func(text string) bool {
		_, ok := listOf(text)
		return ok
	})
	if err != nil || !found {
		return nil, 0, err
	}
	list, _ := listOf(text)
	todos, _ := list["todos"].([]any)
	revision := 1
	if value, ok := list["revision"]; ok {
		revision = revisionOf(value)
	}
	if revision <= 0 {
		return nil, 0, nil
	}
	items, err := fresh(todos)
	if err != nil {
		items = nil
	}
	return items, revision, nil
}

// listOf decodes a stored todo_list result JSON object and reports whether it contains a todos array.
func listOf(text string) (map[string]any, bool) {
	if !strings.Contains(text, `"todos"`) {
		return nil, false
	}
	var list map[string]any
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	if decoder.Decode(&list) != nil {
		return nil, false
	}
	_, ok := list["todos"].([]any)
	return list, ok
}

// carriedHeader identifies preserved task lists reinjected after context compaction.
const carriedHeader = "[Your active task list was preserved across context compression]"

// checkbox returns the plain-text checkbox for an item status in post-compaction display, and [?] for an unknown status.
func checkbox(status string) string {
	switch status {
	case "completed":
		return "[x]"
	case "in_progress":
		return "[>]"
	case "pending":
		return "[ ]"
	case "cancelled":
		return "[~]"
	}
	return "[?]"
}

// Carried formats active (pending/in_progress) tasks and their ancestor items for post-compaction context injection.
func (r registrant) Carried(ctx context.Context, env *tools.Env, session string) string {
	items, _, err := r.current(ctx, env, session)
	if err != nil || len(items) == 0 {
		return ""
	}
	children := map[string][]Item{}
	for _, item := range items {
		if item.Parent != "" {
			children[item.Parent] = append(children[item.Parent], item)
		}
	}
	var render func(item Item, depth int, out *[]string) bool
	render = func(item Item, depth int, out *[]string) bool {
		var below []string
		active := false
		for _, child := range children[item.ID] {
			active = render(child, depth+1, &below) || active
		}
		if keep := item.Status == "pending" || item.Status == "in_progress" || active; keep {
			*out = append(*out, fmt.Sprintf("%s- %s %s. %s (%s)", strings.Repeat("  ", depth), checkbox(item.Status), item.ID, item.Content,
				item.Status))
			*out = append(*out, below...)
			return true
		}
		return false
	}
	lines := []string{carriedHeader}
	for _, item := range items {
		if item.Parent == "" {
			render(item, 0, &lines)
		}
	}
	if len(lines) == 1 {
		return ""
	}
	return strings.Join(lines, "\n")
}

// revisionOf extracts an integer revision number, returning 0 if unset or 1 if non-numeric.
func revisionOf(value any) int {
	if !set(value) {
		return 0
	}
	switch value := value.(type) {
	case bool:
		return 1
	case json.Number:
		if f, err := value.Float64(); err == nil {
			return int(f)
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
			return n
		}
	}
	return 1
}

// write replaces or merges todos into items, validating limits and parent links.
func write(items []Item, todos []any, merge bool) ([]Item, error) {
	var written []Item
	var err error
	if merge {
		written, err = merged(items, todos)
	} else {
		written, err = fresh(todos)
	}
	if err != nil {
		return nil, err
	}
	if len(written) > maxItems {
		return nil, fmt.Errorf("This write produces %d items, exceeding the %d-item limit. Merge or remove items and try again.",
			len(written), maxItems)
	}
	parents(written)
	return written, nil
}

// fresh builds a deduplicated, validated, and ordered task list from raw items.
func fresh(todos []any) ([]Item, error) {
	var items []Item
	for _, todo := range dedupe(todos) {
		item, err := check(todo)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return ordered(items), nil
}

// merged updates existing items by ID and appends new validated items.
func merged(items []Item, todos []any) ([]Item, error) {
	items = slices.Clone(items)
	for _, todo := range dedupe(todos) {
		fields, _ := todo.(map[string]any)
		id := strings.TrimSpace(text(fields["id"]))
		if id == "" {
			continue
		}
		at := slices.IndexFunc(items, func(item Item) bool { return item.ID == id })
		if at < 0 {
			item, err := check(todo)
			if err != nil {
				return nil, err
			}
			items = append(items, item)
			continue
		}
		if set(fields["content"]) {
			items[at].Content = strs.Fit(strings.TrimSpace(text(fields["content"])), contentChars, cutMark)
		}
		if set(fields["status"]) {
			if status := strings.ToLower(strings.TrimSpace(text(fields["status"]))); slices.Contains(statuses, status) {
				items[at].Status = status
			}
		}
		if parent, ok := fields["parent"]; ok {
			items[at].Parent = strings.TrimSpace(text(parent))
		}
	}
	return ordered(items), nil
}

// check normalizes and validates a single raw todo item.
func check(todo any) (Item, error) {
	fields, ok := todo.(map[string]any)
	if !ok {
		return Item{ID: "?", Content: "(invalid item)", Status: "pending"}, nil
	}
	id := cmp.Or(strings.TrimSpace(text(fields["id"])), "?")
	content := strings.TrimSpace(text(fields["content"]))
	if content == "" {
		return Item{}, fmt.Errorf("Todo item '%s' has empty or missing content. Each item must have a non-empty description.", id)
	}
	status := "pending"
	if value, ok := fields["status"]; ok {
		status = strings.ToLower(strings.TrimSpace(text(value)))
	}
	if !slices.Contains(statuses, status) {
		status = "pending"
	}
	item := Item{ID: id, Content: strs.Fit(content, contentChars, cutMark), Status: status}
	if parent := strings.TrimSpace(text(fields["parent"])); set(fields["parent"]) && parent != id {
		item.Parent = parent
	}
	return item, nil
}

// text converts a JSON field value to string, returning "" for nil.
func text(value any) string {
	switch value := value.(type) {
	case nil:
		return ""
	case string:
		return value
	case json.Number:
		return value.String()
	case bool:
		return strconv.FormatBool(value)
	}
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

// set reports whether value is non-nil and non-empty/non-zero.
func set(value any) bool {
	switch value := value.(type) {
	case nil:
		return false
	case string:
		return value != ""
	case bool:
		return value
	case json.Number:
		f, err := value.Float64()
		return err != nil || f != 0
	case []any:
		return len(value) > 0
	case map[string]any:
		return len(value) > 0
	}
	return true
}

// dedupe keeps the last entry for each duplicate item ID while preserving order.
func dedupe(todos []any) []any {
	last := map[string]int{}
	keys := make([]string, len(todos))
	for i, todo := range todos {
		key := "__invalid_" + strconv.Itoa(i)
		if fields, ok := todo.(map[string]any); ok {
			key = cmp.Or(strings.TrimSpace(text(fields["id"])), "?")
		}
		keys[i], last[key] = key, i
	}
	var out []any
	for i, todo := range todos {
		if last[keys[i]] == i {
			out = append(out, todo)
		}
	}
	return out
}

// ordered moves an in_progress item ahead of earlier pending items in flat lists.
func ordered(items []Item) []Item {
	active, pending := -1, -1
	for i, item := range items {
		if item.Parent != "" {
			return items
		}
		if item.Status == "in_progress" && active < 0 {
			active = i
		}
		if item.Status == "pending" && pending < 0 {
			pending = i
		}
	}
	if active < 0 || pending < 0 || pending >= active {
		return items
	}
	moved := items[active]
	out := slices.Delete(slices.Clone(items), active, active+1)
	return slices.Insert(out, pending, moved)
}

// parents clears missing or cyclic parent references so affected items become top-level.
func parents(items []Item) {
	at := map[string]int{}
	for i, item := range items {
		at[item.ID] = i
	}
	for i := range items {
		if _, ok := at[items[i].Parent]; items[i].Parent != "" && !ok {
			items[i].Parent = ""
		}
	}
	for i := range items {
		seen := map[string]bool{items[i].ID: true}
		for node := items[i]; node.Parent != ""; node = items[at[node.Parent]] {
			if seen[node.Parent] {
				items[i].Parent = ""
				break
			}
			seen[node.Parent] = true
		}
	}
}
