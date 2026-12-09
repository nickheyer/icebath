package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"github.com/dlclark/regexp2/v2"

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

// The tools icebath has, for picking the tool pattern on a hook or a webhook: read when a page needs them, and kept so a pattern can be
// worded with tool titles. They are taken in on the UI loop, under a lock so any goroutine can word a pattern
type tools struct {
	service toolsv1connect.ToolServiceClient
	mu      sync.Mutex
	list    []*toolsv1.Tool
	// Title of each tool by its name, whether the tools were read at all, and the count of the times they were taken in
	titles map[string]string
	read   bool
	gen    int
}

// Reads the profile tools, sorts them off the UI loop and takes them in on it, then runs then with the read error, nil when the read
// worked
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

// Takes in the tools as read, with the title of each by its name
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

// Tools as last read
func (t *tools) all() []*toolsv1.Tool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.list
}

// Tools as last read, the count of the times they were taken in, and whether they were read at all
func (t *tools) state() ([]*toolsv1.Tool, int, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.list, t.gen, t.read
}

// titled returns the title for the tool with the name, and false when no tool read has that name
func (t *tools) titled(name string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	title, ok := t.titles[name]
	return title, ok
}

// title returns the title for the tool with the name, or the name when no tool read has it
func (t *tools) title(name string) string {
	if title, ok := t.titled(name); ok {
		return title
	}
	return name
}

// words turns a pattern into words for a user: the title for each part that is a tool name, and any other part as written
func (t *tools) words(pattern string) string {
	var said []string
	for _, part := range parts(pattern) {
		said = append(said, t.title(part))
	}
	return strs.And(said)
}

// shown returns the row text for the pattern held, or nothing when there is no pattern so the setting says what is in effect
func (t *tools) shown(ask tui.Ask) string {
	pattern := held(ask)
	if pattern == "" {
		return ""
	}
	return t.words(pattern)
}

// held returns the pattern in the picker request, trimmed
func held(ask tui.Ask) string {
	pattern, _ := tui.Held(ask.Values[ask.Key])
	return strings.TrimSpace(pattern)
}

// parts splits a pattern at each | outside any group or set and drops the blank parts. Each part keeps its spaces, like the hook match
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

// matcher returns a test of whether a whole tool name matches the pattern, in the same way a hook matches. A pattern that does not compile
// matches only a tool with exactly that name. The pattern is compiled once, for every name tested after
func matcher(pattern string) func(name string) bool {
	re, err := regexp2.Compile(`\A(?:`+pattern+`)\z`, regexp2.None)
	if err != nil {
		return func(name string) bool { return name == pattern }
	}
	return func(name string) bool {
		ok, _ := re.MatchString(name)
		return ok
	}
}

// The tools as choices under their groups, what each lets the agent do beside it, those the pattern matches first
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

// ticks caches the tool picker's contents for one tool list, pattern and look: the listed tools, their rows, and for each tool whether the
// pattern lists it by name and whether the pattern covers it without listing it.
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

// Opens the tool picker over the hub: a row to type a pattern, then each tool under its group, ticked while the pattern lists it by name.
// Enter ticks or unticks a tool and gives the pattern back at once. While the pattern lists a tool, the empty key clears the pattern,
// which means every tool. The tools as last read show at once and are read again behind them. Until they are first read, the note along
// the bottom says they are being read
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
	// While the pattern lists tools, the empty key leaves it empty.
	emptying = func() {
		if pattern == "" {
			hub.Empties(nil, nil)
			return
		}
		hub.Empties(list, func() tea.Cmd { return tea.Batch(hub.Close(list), keep("")) })
	}
	var shown ticks
	// Makes what the list shows again once the tools read, the pattern or the look changed since it was made, the pattern compiled once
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
	// tool returns the tool on row i, or nil outside the tool rows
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
		// fresh rebuilds the rows only after the tools, the pattern or the look changed, and the same rows come back while nothing changed
		Rows: func() [][]string {
			fresh()
			return shown.rows
		},
		Group: func(i int) string { return tool(i).GetGroup() },
		Words: func(i int) string { return tool(i).GetAbout() },
		Detail: func(i int) []string {
			switch {
			case i == 0:
				return []string{"Tool names joined by |, or a pattern such as web_.* for every tool whose name starts with web_."}
			case tool(i) == nil:
				return nil
			}
			lines := []string{strs.Full(tool(i).GetAbout())}
			if shown.covered[i-1] {
				lines = append(lines, render.Dim("The pattern covers it.", kit.Env.Theme))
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
				return []wm.Hint{{Action: "hub.use", Label: "untick"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "tick"}}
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
		hub.Busy("Reading the tools...")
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

// Asks for a pattern typed, the one held in the field to change, an empty one standing for every tool
func (t *tools) typed(kit *tui.Kit, hub *cards.Hub, pattern string, keep func(next string) tea.Cmd) tea.Cmd {
	field := cards.Field{ID: "pattern", Label: "Tools", Value: pattern, Select: true, Check: func(typed string) string {
		typed = strings.TrimSpace(typed)
		if typed == "" {
			return ""
		}
		if _, err := regexp2.Compile(`\A(?:`+typed+`)\z`, regexp2.None); err != nil {
			return "This is not a pattern of tool names. Join names with |, such as terminal|write_file."
		}
		return ""
	}, Help: "Tool names joined by |, or a pattern."}
	var form *cards.Form
	form = cards.NewForm(kit.Env, cards.FormSpec{Title: "Tools", Fields: []cards.Field{field}, Submit: "Save",
		Done: func(_ *cards.Form, values map[string]string) tea.Cmd {
			return tea.Batch(hub.Close(form), keep(strings.TrimSpace(values["pattern"])))
		}})
	return hub.Push(form)
}
