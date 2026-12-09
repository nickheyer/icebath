package app

import (
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// pageRow is a row on an area page that this plugin builds: its cells, the detail pane text for the row, and what its keys do
type pageRow struct {
	// group is the heading above the row. It is empty when the row has no heading
	group  string
	cells  []string
	detail []string
	// facts returns the row's labeled values for the detail pane, given whether the list cut the row's value cell. It is nil when the row
	// has no facts.
	facts func() []render.Fact
	hints []wm.Hint
	// words has more text for a search to match besides the cells
	words  string
	use    func(l *cards.List) tea.Cmd
	remove func(l *cards.List) tea.Cmd
	// move moves the row up by -1 or down by 1 in a list where the order matters. It is nil when the row does not move
	move func(l *cards.List, by int) tea.Cmd
}

// pageSpec describes a page of rows. The list builds the rows again each time it reads them, unless made is set. With made set, the list
// builds the rows again when their inputs change, and also once a second
type pageSpec struct {
	title, key string
	// intro returns the lines above the rows, which keep their count for the page's life. status returns the frame's trailer for state that
	// changes, so a change does not move any row. Each is nil when the page does not use it.
	intro  func() []string
	status func() string
	rows   func() []pageRow
	empty  func() string
	// add is the action that alt+n runs from any row. It is nil when the page adds nothing
	add func() tea.Cmd
	// refresh reads the page content again. It is nil when the page reads nothing
	refresh func() tea.Cmd
	// made returns a count that moves each time the row inputs change. pageList adds the theme, the key map and the app language to the
	// count itself, so made leaves them out. The list reads its rows whenever any card receives a message, so it builds them again only
	// when one of these counts moves, and once a second for inputs without a count, such as the names that a picker learns after the rows
	// were built. When made is nil, the list builds the rows again each time it reads them
	made func() uint64
}

// pageMade records the inputs for a page build: the page count, the theme, the key map version and the language version
type pageMade struct {
	made, keys, words uint64
	look              theme.ID
}

// pageKept records the inputs for the last build of page rows or intro lines, and when that build happened. ok reports whether a build
// happened
type pageKept struct {
	made pageMade
	at   time.Time
	ok   bool
}

// stale reports whether the page must build its content again for the inputs in now: after the inputs change, and once a second. When it
// reports true, it records now and the current time for the new build
func (k *pageKept) stale(now pageMade) bool {
	if k.ok && k.made == now && time.Since(k.at) < time.Second {
		return false
	}
	k.made, k.at, k.ok = now, time.Now(), true
	return true
}

// pageList builds the list for a page: the rows under their headings, in the columns that option rows use, with the selected row explained
// in the detail pane under the list
func pageList(kit *tui.Kit, spec pageSpec) *cards.List {
	var shown []pageRow
	// cells has the row cells from the last build. Rows returns the same slice while the inputs stay the same, and the intro closure does
	// the same for its lines
	var cells [][]string
	var rowsKept, introKept pageKept
	made := func() pageMade {
		return pageMade{made: spec.made(), keys: kit.Env.Keys.Version(), words: lang.Version(), look: kit.Env.Theme.ID()}
	}
	intro := spec.intro
	if spec.made != nil && spec.intro != nil {
		var said []string
		intro = func() []string {
			if introKept.stale(made()) {
				said = spec.intro()
			}
			return said
		}
	}
	free := map[string]bool{"hub.add": spec.add != nil, "hub.refresh": spec.refresh != nil}
	var list *cards.List
	list = cards.NewList(kit.Env, cards.ListSpec{
		Title:   spec.title,
		Glyph:   kit.Env.Theme.Glyphs.Settings,
		Key:     spec.key,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   intro,
		Status:  spec.status,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			if spec.made != nil && !rowsKept.stale(made()) {
				return cells
			}
			shown = spec.rows()
			cells = make([][]string, len(shown))
			for i, row := range shown {
				cells[i] = row.cells
			}
			return cells
		},
		Group:  func(i int) string { return shown[i].group },
		Words:  func(i int) string { return shown[i].words },
		Detail: func(i int) []string { return shown[i].detail },
		Facts: func(i int) []render.Fact {
			if facts := shown[i].facts; facts != nil {
				return facts()
			}
			return nil
		},
		Empty: spec.empty,
		Free:  free,
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				if spec.add != nil {
					return []wm.Hint{{Action: "hub.add", Label: "add"}}
				}
				return nil
			}
			return shown[i].hints
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(shown) || shown[i].use == nil {
					return nil
				}
				return shown[i].use(l)
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(shown) || shown[i].remove == nil {
					return nil
				}
				return shown[i].remove(l)
			},
			"hub.up": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(shown) || shown[i].move == nil {
					return nil
				}
				return shown[i].move(l, -1)
			},
			"hub.down": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(shown) || shown[i].move == nil {
					return nil
				}
				return shown[i].move(l, 1)
			},
			"hub.add": func(*cards.List, int) tea.Cmd {
				if spec.add == nil {
					return nil
				}
				return spec.add()
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				if spec.refresh == nil {
					return nil
				}
				return spec.refresh()
			},
		},
	})
	list.ToggleDetail()
	return list
}

// rowsMemo keeps the rows that a list built last and the key for that build. A list that reads its rows on every frame gets the same rows
// back, which it recognizes as unchanged, until the key changes
type rowsMemo struct {
	key  string
	rows [][]string
}

// of returns the rows for key, and calls made to build them again only when key differs from the last key
func (m *rowsMemo) of(key string, made func() [][]string) [][]string {
	if m.rows == nil || m.key != key {
		m.key, m.rows = key, made()
	}
	return m.rows
}

// dayLook returns the key for rows styled in theme t that show times relative to today: the theme name, the theme serial and the current
// date
func dayLook(t theme.Theme) string {
	return t.Name + " " + strconv.FormatUint(t.Serial, 10) + " " + time.Now().Format(time.DateOnly)
}

// readsOf returns a count that moves each time the options read their settings or save a setting, or 0 before the options exist. A page
// that builds rows from settings uses this count to build them again
func readsOf(options *configapp.Rows) uint64 {
	if options == nil {
		return 0
	}
	return options.Version()
}

// optionRow returns the row for a setting under the group heading, with the cells, detail, facts and actions that Settings uses for that
// setting
func optionRow(options *configapp.Rows, setting *configv1.Setting, group string) pageRow {
	return pageRow{group: group, cells: options.Cells(setting), detail: options.Detail(setting), hints: options.Hints(setting),
		facts: func() []render.Fact { return options.Facts(setting) },
		words: setting.GetDescription() + " " + setting.GetKey(),
		use:   func(*cards.List) tea.Cmd { return options.Change(setting) },
		remove: func(l *cards.List) tea.Cmd {
			return options.Reset(l, setting)
		}}
}

// optionRows returns the option rows for the settings under the group heading, and skips nil settings, which are keys that the listing
// lacks
func optionRows(options *configapp.Rows, group string, settings ...*configv1.Setting) []pageRow {
	var rows []pageRow
	for _, setting := range settings {
		if setting != nil {
			rows = append(rows, optionRow(options, setting, group))
		}
	}
	return rows
}

// openRow returns a row that opens a page inside this page. Its cells are the name, the forward mark and the inside text, and the detail
// pane and the search words use about
func openRow(kit *tui.Kit, name, inside, about string, open func() tea.Cmd) pageRow {
	t := kit.Env.Theme
	return pageRow{cells: []string{name, render.Dim(t.Glyphs.Forward, t), render.Dim(inside, t)}, detail: []string{about},
		hints: []wm.Hint{{Action: "hub.use", Label: "open"}}, words: about, use: func(*cards.List) tea.Cmd { return open() }}
}

// advancedRow returns the row that opens the advanced settings, with the cells that the option rows give for that row. It returns nil when
// ok is false because there are too few advanced settings for a separate row
func advancedRow(cells []string, open func() tea.Cmd, ok bool, about string) []pageRow {
	if !ok {
		return nil
	}
	return []pageRow{{cells: cells, detail: []string{about}, hints: []wm.Hint{{Action: "hub.use", Label: "open"}}, words: about,
		use: func(*cards.List) tea.Cmd { return open() }}}
}

// addRow returns the last row in group, which adds an item. Its cells are the words and the forward mark, and the detail pane shows about
func addRow(kit *tui.Kit, group, words, about string, add func() tea.Cmd) pageRow {
	t := kit.Env.Theme
	return pageRow{group: group, cells: []string{words, render.Dim(t.Glyphs.Forward, t), ""}, detail: []string{about},
		hints: []wm.Hint{{Action: "hub.use", Label: "add"}}, words: "add new " + words, use: func(*cards.List) tea.Cmd { return add() }}
}

// changed returns the mark that option rows put on a value that replaces the value that would apply without it. It returns an empty
// string when own is false
func changed(kit *tui.Kit, own bool) string {
	if !own {
		return ""
	}
	if kit.Env.Theme.Plain {
		return render.Cool("*", kit.Env.Theme)
	}
	return render.Cool("●", kit.Env.Theme)
}

// pageArgument splits the argument that the menu passes to an area screen into the profile to show and the job to open first
func pageArgument(argument string) (string, string) {
	name, job := profile.Split(argument)
	return name, strings.TrimSpace(job)
}

// quoted returns text as a YAML value, or null when text is empty
func quoted(text string) string {
	if text == "" {
		return "null"
	}
	return yamlText(text)
}

// groupOf decodes a setting value into a map of named values. It returns nil when the value does not decode to a map
func groupOf(value string) map[string]any {
	var decoded map[string]any
	if yaml.Unmarshal([]byte(value), &decoded) != nil {
		return nil
	}
	return decoded
}

// yamlText encodes text as a YAML string
func yamlText(text string) string {
	encoded, _ := yaml.Marshal(text)
	return strings.TrimSpace(string(encoded))
}

// plain returns the string in a YAML value, or an empty string when the value is null or not a string
func plain(text string) string {
	var held string
	if yaml.Unmarshal([]byte(text), &held) != nil {
		return ""
	}
	return held
}
