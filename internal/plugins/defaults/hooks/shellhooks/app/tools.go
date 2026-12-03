package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"
	"github.com/dlclark/regexp2/v2"

	shellhooks "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// The tools icebath has, which a pattern of the tools of a hook or a webhook picks from: read when a page needs them, and kept so a pattern
// is said by the names of its tools. Taken in on the UI loop, under a lock so the words of a pattern may be asked for from anywhere
type tools struct {
	service toolsv1connect.ToolServiceClient
	mu      sync.Mutex
	list    []*toolsv1.Tool
	// Title of each tool by its name, whether the tools were read at all, and the count of the times they were taken in
	titles map[string]string
	read   bool
	gen    int
}

// Reads the tools of the profile, sorted off the UI loop and taken in on it, then runs then with why they could not be read, nil when they
// were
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

// Title of the tool of the name, false for a name no tool read has
func (t *tools) titled(name string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	title, ok := t.titles[name]
	return title, ok
}

// Title of the tool of the name, the name itself for one not read
func (t *tools) title(name string) string {
	if title, ok := t.titled(name); ok {
		return title
	}
	return name
}

// A pattern as a person reads it: the titles of the tools it names one by one, and any other part of it as it is written
func (t *tools) words(pattern string) string {
	var said []string
	for _, part := range parts(pattern) {
		said = append(said, t.title(part))
	}
	return strs.And(said)
}

// What a row shows for a pattern held, nothing for none so the setting says what is in effect
func (t *tools) shown(ask tui.Ask) string {
	pattern := held(ask)
	if pattern == "" {
		return ""
	}
	return t.words(pattern)
}

// Pattern the picker is asked about
func held(ask tui.Ask) string {
	pattern, _ := tui.Held(ask.Values[ask.Key])
	return strings.TrimSpace(pattern)
}

// Parts of a pattern joined by | outside of any group or set, each trimmed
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

// Tells whether the pattern matches the name of a tool as a hook matches it, the whole name; a pattern that is no expression matches the
// name it spells alone. The pattern is compiled once, for every name asked about after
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

// What the picker of tools shows, made once for the tools as read, the pattern and the look: the tools listed, the rows, the lines above
// them, and for each tool whether the pattern names it and whether it covers it without naming it
type ticks struct {
	ok      bool
	gen     int
	pattern string
	look    theme.ID
	listed  []*toolsv1.Tool
	rows    [][]string
	intro   []string
	named   []bool
	covered []bool
}

// Opens the tools to tick over the hub: every tool, then each tool under its group ticked while the pattern names it, enter ticking or
// unticking it and handing the pattern back at once, and last a row to type a pattern of names. The tools as last read show at once and are
// read again behind them; while they were never read the note along the bottom says they are being read
func (t *tools) open(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
	pattern := held(ask)
	every := "Every tool"
	if len(ask.First) > 0 && ask.First[0].Title != "" {
		every = ask.First[0].Title
	}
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
	// While the pattern lists tools, the empty key picks every tool, like the first row.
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
		next := ticks{ok: true, gen: gen, pattern: pattern, look: look.ID(), listed: listed, rows: make([][]string, 0, len(listed)+2),
			named: make([]bool, len(listed)), covered: make([]bool, len(listed))}
		next.rows = append(next.rows, []string{kit.Mark(true, pattern == ""), every, ""},
			[]string{"", "Type a pattern", render.Dim(look.Glyphs.Forward, look)})
		for i, tool := range listed {
			box := "[ ]"
			if next.named[i] = slices.Contains(named, tool.GetName()); next.named[i] {
				box = "[x]"
			}
			next.covered[i] = !next.named[i] && pattern != "" && matching(tool.GetName())
			next.rows = append(next.rows, []string{box, cmp.Or(tool.GetTitle(), tool.GetName()), render.Dim(tool.GetName(), look)})
		}
		next.intro = slices.Clone(ask.Intro)
		if extra := t.unnamed(named); extra != "" {
			next.intro = append(next.intro, "The pattern also holds "+extra+".")
		}
		shown = next
	}
	// Tool of row i, nil for the rows before the tools and for no row
	tool := func(i int) *toolsv1.Tool {
		if i < 2 || i-2 >= len(shown.listed) {
			return nil
		}
		return shown.listed[i-2]
	}
	list = cards.NewList(kit.Env, cards.ListSpec{
		Title:   cmp.Or(ask.Title, "Tools"),
		Key:     "pick:tools:" + ask.Key,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Bar:     true,
		Intro:   func() []string { return shown.intro },
		Columns: []render.Column{{}, {}, {Flex: 1}},
		// The rows are made again only once the tools, the pattern or the look changed, and handed back as the very rows while they did not
		Rows: func() [][]string {
			fresh()
			return shown.rows
		},
		Group: func(i int) string { return tool(i).GetGroup() },
		Words: func(i int) string { return tool(i).GetAbout() },
		Detail: func(i int) []string {
			switch {
			case i == 0:
				return []string{"Leaves no tool out."}
			case i == 1:
				return []string{"Tool names joined by |, or a pattern such as web_.* for every tool whose name starts so."}
			case tool(i) == nil:
				return nil
			}
			lines := []string{strs.Full(tool(i).GetAbout())}
			if shown.covered[i-2] {
				lines = append(lines, render.Dim("The pattern covers it.", kit.Env.Theme))
			}
			return lines
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0:
				return nil
			case i == 0:
				return []wm.Hint{{Action: "hub.use", Label: "choose"}}
			case i == 1:
				return []wm.Hint{{Action: "hub.use", Label: "type"}}
			case tool(i) == nil:
				return nil
			case shown.named[i-2]:
				return []wm.Hint{{Action: "hub.use", Label: "untick"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "tick"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch {
				case i == 0:
					return tea.Batch(hub.Close(l), keep(""))
				case i == 1:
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
			return hub.Fail(tui.Reason(err))
		}
		hub.Quiet()
		return nil
	}))
}

// Parts of the pattern that name no tool read, in words, empty for none
func (t *tools) unnamed(named []string) string {
	var extra []string
	for _, part := range named {
		if _, ok := t.titled(part); !ok {
			extra = append(extra, part)
		}
	}
	return shellhooks.ToolWords(strings.Join(extra, "|"))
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
