package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"

	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// tools caches tool definitions for formatting and picking hook tool matchers.
type tools struct {
	service toolsv1connect.ToolServiceClient
	mu      sync.Mutex
	list    []*toolsv1.Tool
	// Cached tool titles by name, load flag, and update counter.
	titles map[string]string
	read   bool
	gen    int
}

// load fetches and sorts profile tools asynchronously, then calls then.
func (t *tools) load(kit *tui.Kit, profile string, then func(err error) tea.Cmd) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		response, err := t.service.List(kit.Env.Ctx, &toolsv1.ListRequest{Profile: profile})
		var listed []*toolsv1.Tool
		if err == nil {
			listed = slices.Clone(response.GetTools())
			slices.SortStableFunc(listed, func(a, b *toolsv1.Tool) int {
				return cmp.Or(strings.Compare(a.GetGroup(), b.GetGroup()), strings.Compare(a.GetTitle(), b.GetTitle()))
			})
		}
		return func() tea.Cmd {
			if err == nil {
				t.take(listed)
			}
			if then != nil {
				return then(err)
			}
			return nil
		}
	})
}

// take stores the loaded tool list and title map.
func (t *tools) take(listed []*toolsv1.Tool) {
	titles := make(map[string]string, len(listed))
	for _, tool := range listed {
		titles[tool.GetName()] = cmp.Or(tool.GetTitle(), tool.GetName())
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.list, t.titles, t.read = listed, titles, true
	t.gen++
}

// all returns the cached tool list.
func (t *tools) all() []*toolsv1.Tool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.list
}

// state returns the cached tool list, generation counter, and load flag.
func (t *tools) state() ([]*toolsv1.Tool, int, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.list, t.gen, t.read
}

// titled returns the display title for tool name, or false if unknown.
func (t *tools) titled(name string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	title, ok := t.titles[name]
	return title, ok
}

// title returns the display title for tool name, falling back to name.
func (t *tools) title(name string) string {
	if title, ok := t.titled(name); ok {
		return title
	}
	return name
}

// words converts a pipe-separated tool pattern into readable titles.
func (t *tools) words(pattern string) string {
	var said []string
	for _, part := range parts(pattern) {
		said = append(said, t.title(part))
	}
	return strs.And(said)
}

// shown formats the active tool pattern for display, or empty when unset.
func (t *tools) shown(ask tui.Ask) string {
	pattern := held(ask)
	if pattern == "" {
		return ""
	}
	return t.words(pattern)
}

// held returns the trimmed pattern from a picker request.
func held(ask tui.Ask) string {
	pattern, _ := tui.Held(ask.Values[ask.Key])
	return strings.TrimSpace(pattern)
}

// parts splits pattern on top-level | operators and drops blank entries.
func parts(pattern string) []string {
	var out []string
	depth, start, escaped := 0, 0, false
	for i, r := range pattern {
		switch {
		case escaped:
			escaped = false
		case r == '\\':
			escaped = true
		case r == '(' || r == '[':
			depth++
		case r == ')' || r == ']':
			depth = max(0, depth-1)
		case r == '|' && depth == 0:
			out = append(out, pattern[start:i])
			start = i + 1
		}
	}
	out = append(out, pattern[start:])
	return slices.DeleteFunc(out, func(part string) bool { return strings.TrimSpace(part) == "" })
}

// matcher compiles a full-string tool name regex, falling back to exact match on syntax error.
func matcher(pattern string) func(name string) bool {
	re, err := shellconfig.Pattern(pattern)
	if err != nil {
		return func(name string) bool { return name == pattern }
	}
	return func(name string) bool {
		ok, _ := re.MatchString(name)
		return ok
	}
}

// choices returns tool choices grouped and ordered with pattern matches first.
func (t *tools) choices(pattern string) []tui.Choice {
	var first, rest []tui.Choice
	matching := matcher(pattern)
	for _, tool := range t.all() {
		choice := tui.Choice{ID: tool.GetName(), Title: cmp.Or(tool.GetTitle(), tool.GetName()), Detail: strings.TrimSuffix(tool.GetAbout(), "."),
			Group: tool.GetGroup()}
		if pattern != "" && matching(tool.GetName()) {
			first = append(first, choice)
			continue
		}
		rest = append(rest, choice)
	}
	return append(first, rest...)
}

// ticks caches rendered rows and match flags for the tool picker.
type ticks struct {
	ok      bool
	gen     int
	pattern string
	look    theme.ID
	listed  []*toolsv1.Tool
	rows    [][]string
	named   []bool
	covered []bool
}

// open pushes the interactive tool matcher picker onto the hub.
func (t *tools) open(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	pattern := held(ask)
	var list *cards.List
	var emptying func()
	keep := func(next string) tea.Cmd {
		pattern = next
		emptying()
		value := "null"
		if next != "" {
			value = strconv.Quote(next)
		}
		return ask.Done(map[string]string{ask.Key: value})
	}
	// Bind clear action while a pattern is active.
	emptying = func() {
		if pattern == "" {
			hub.Empties(nil, nil)
			return
		}
		hub.Empties(list, func() tea.Cmd { return tea.Batch(hub.Close(list), keep("")) })
	}
	var shown ticks
	// Rebuild rows only when tools, pattern, or theme change.
	fresh := func() {
		listed, gen, _ := t.state()
		look := kit.Env.Theme
		if shown.ok && shown.gen == gen && shown.pattern == pattern && shown.look == look.ID() {
			return
		}
		named := parts(pattern)
		matching := matcher(pattern)
		next := ticks{ok: true, gen: gen, pattern: pattern, look: look.ID(), listed: listed, rows: make([][]string, 0, len(listed)+1),
			named: make([]bool, len(listed)), covered: make([]bool, len(listed))}
		next.rows = append(next.rows, []string{"", "Type a pattern", render.Dim(look.Glyphs.Forward, look)})
		for i, tool := range listed {
			box := "[ ]"
			if next.named[i] = slices.Contains(named, tool.GetName()); next.named[i] {
				box = "[x]"
			}
			next.covered[i] = !next.named[i] && pattern != "" && matching(tool.GetName())
			next.rows = append(next.rows, []string{box, cmp.Or(tool.GetTitle(), tool.GetName()), render.Dim(tool.GetName(), look)})
		}
		shown = next
	}
	// tool returns the tool at row index i, or nil for non-tool rows.
	tool := func(i int) *toolsv1.Tool {
		if i < 1 || i-1 >= len(shown.listed) {
			return nil
		}
		return shown.listed[i-1]
	}
	list = cards.NewList(kit.Env, cards.ListSpec{
		Title:   cmp.Or(ask.Title, "Tools"),
		Key:     "pick:tools:" + ask.Key,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   func() []string { return ask.Intro },
		Columns: []render.Column{{}, {}, {Flex: 1}},
		// fresh caches rows until tools, pattern, or theme change.
		Rows: func() [][]string {
			fresh()
			return shown.rows
		},
		Group: func(i int) string { return tool(i).GetGroup() },
		Words: func(i int) string { return tool(i).GetAbout() },
		Detail: func(i int) []string {
			switch {
			case i == 0:
				return []string{"Tool names joined by |, or a regex pattern such as web_.*."}
			case tool(i) == nil:
				return nil
			}
			lines := []string{strs.Full(tool(i).GetAbout())}
			if shown.covered[i-1] {
				lines = append(lines, render.Dim("Matched by pattern.", kit.Env.Theme))
			}
			return lines
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0:
				return nil
			case i == 0:
				return []wm.Hint{{Action: "hub.use", Label: "type"}}
			case tool(i) == nil:
				return nil
			case shown.named[i-1]:
				return []wm.Hint{{Action: "hub.use", Label: "uncheck"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "check"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch {
				case i == 0:
					return t.typed(kit, hub, pattern, keep)
				case tool(i) == nil:
					return nil
				}
				name := tool(i).GetName()
				named := parts(pattern)
				if at := slices.Index(named, name); at >= 0 {
					named = slices.Delete(named, at, at+1)
				} else {
					named = append(named, name)
				}
				next := strings.Join(named, "|")
				cmd := keep(next)
				l.Refresh()
				return cmd
			},
		},
	})
	list.ToggleDetail()
	_, _, read := t.state()
	if !read {
		hub.Busy("Loading tools...")
	}
	pushed := hub.Push(list)
	emptying()
	return tea.Batch(pushed, t.load(kit, ask.Profile, func(err error) tea.Cmd {
		list.Refresh()
		switch {
		case read:
			return nil
		case err != nil:
			return hub.Fail(lang.Reason(err))
		}
		hub.Quiet()
		return nil
	}))
}

// typed opens a form to enter a raw tool-name regex pattern.
func (t *tools) typed(kit *tui.Kit, hub *cards.Hub, pattern string, keep func(next string) tea.Cmd) tea.Cmd {
	field := cards.Field{ID: "pattern", Label: "Tools", Value: pattern, Select: true, Check: func(typed string) string {
		typed = strings.TrimSpace(typed)
		if typed == "" {
			return ""
		}
		if _, err := shellconfig.Pattern(typed); err != nil {
			return "Invalid tool pattern. Join names with |, such as terminal|write_file."
		}
		return ""
	}, Help: "Tool names joined by |, or a regex pattern."}
	var form *cards.Form
	form = cards.NewForm(kit.Env, cards.FormSpec{Title: "Tools", Fields: []cards.Field{field}, Submit: "Save",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			return tea.Batch(hub.Close(form), keep(strings.TrimSpace(values["pattern"])))
		}})
	return hub.Push(form)
}
