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

// One row of a page of the areas this plugin builds: what it shows, what the pane under the list says of it, and what its keys do
type pageRow struct {
	// Heading the row is listed under, none for a row under no heading
	group  string
	cells  []string
	detail []string
	// facts returns the row's labeled values for the detail pane, given whether the list cut the row's value cell. It is nil when the row
	// has no facts.
	facts func() []render.Fact
	hints []wm.Hint
	// Words a search reads besides the cells
	words  string
	use    func(l *cards.List) tea.Cmd
	remove func(l *cards.List) tea.Cmd
	// Moves the row up a list whose order matters, by -1, or down, by 1; nil for a row that does not move
	move func(l *cards.List, by int) tea.Cmd
}

// A page of rows, made again each time the list reads them, or for a page that counts what they are made of only once that moved
type pageSpec struct {
	title, key string
	// intro returns the lines above the rows, which keep their count for the page's life. status returns the frame's trailer for state that
	// changes, so a change does not move any row. Each is nil when the page does not use it.
	intro  func() []string
	status func() string
	rows   func() []pageRow
	empty  func() string
	// What alt+n adds from any row, nil for a page that adds nothing
	add func() tea.Cmd
	// Reads what the page shows again, nil for a page that reads nothing
	refresh func() tea.Cmd
	// Count that moves each time what the rows are made of changes, besides the look, the keys and the words of the app, which the list
	// follows itself. The list reads its rows whenever any card took a message, so the rows are made again only once one of these moved,
	// and once a second for what no count follows, such as the names a picker learns after the rows were made. Nil for rows made again each
	// time the list reads them
	made func() uint64
}

// What the rows of a page were made for: the page's own count, the look, the keys and the words of the app
type pageMade struct {
	made, keys, words uint64
	look              theme.ID
}

// What a page said last was made for, and when
type pageKept struct {
	made pageMade
	at   time.Time
	ok   bool
}

// Whether what the page says must be made again for what it is made of now: once that moved, and once a second. Notes the time it is
// made again
func (k *pageKept) stale(now pageMade) bool {
	if k.ok && k.made == now && time.Since(k.at) < time.Second {
		return false
	}
	k.made, k.at, k.ok = now, time.Now(), true
	return true
}

// List of a page: the rows under their headings in the columns option rows take, the row in hand explained under the list
func pageList(kit *tui.Kit, spec pageSpec) *cards.List {
	var shown []pageRow
	// Cells of the rows and the lines above them as last made, handed back as the very ones while what they are made of did not move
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

// Rows of a list as last made and what they were made for, so a list that reads its rows on every frame gets the very rows of before, which
// it knows as unchanged, until what they show changed
type rowsMemo struct {
	key  string
	rows [][]string
}

// Rows for the key, made again only for another key than the last
func (m *rowsMemo) of(key string, made func() [][]string) [][]string {
	if m.rows == nil || m.key != key {
		m.key, m.rows = key, made()
	}
	return m.rows
}

// What rows in the theme read on a day are made for: the look they are styled in and the day their times are told from
func dayLook(t theme.Theme) string {
	return t.Name + " " + strconv.FormatUint(t.Serial, 10) + " " + time.Now().Format(time.DateOnly)
}

// Count that moves each time the settings of the options are read or one of them is kept, nothing before the options are made: the
// rows a page makes of settings are made again by it
func readsOf(options *configapp.Rows) uint64 {
	if options == nil {
		return 0
	}
	return options.Version()
}

// Row of a setting as Settings draws and changes it, under the heading
func optionRow(options *configapp.Rows, setting *configv1.Setting, group string) pageRow {
	return pageRow{group: group, cells: options.Cells(setting), detail: options.Detail(setting), hints: options.Hints(setting),
		facts: func() []render.Fact { return options.Facts(setting) },
		words: setting.GetDescription() + " " + setting.GetKey(),
		use:   func(*cards.List) tea.Cmd { return options.Change(setting) },
		remove: func(l *cards.List) tea.Cmd {
			return options.Reset(l, setting)
		}}
}

// Rows of the settings with the keys, those not listed left out
func optionRows(options *configapp.Rows, group string, settings ...*configv1.Setting) []pageRow {
	var rows []pageRow
	for _, setting := range settings {
		if setting != nil {
			rows = append(rows, optionRow(options, setting, group))
		}
	}
	return rows
}

// Row that opens a page inside this one: its name, the mark of a row that opens, what is inside, and in the pane what it is
func openRow(kit *tui.Kit, name, inside, about string, open func() tea.Cmd) pageRow {
	t := kit.Env.Theme
	return pageRow{cells: []string{name, render.Dim(t.Glyphs.Forward, t), render.Dim(inside, t)}, detail: []string{about},
		hints: []wm.Hint{{Action: "hub.use", Label: "open"}}, words: about, use: func(*cards.List) tea.Cmd { return open() }}
}

// Row of the advanced settings as the option rows give it, nothing when there are too few to put behind a row
func advancedRow(cells []string, open func() tea.Cmd, ok bool, about string) []pageRow {
	if !ok {
		return nil
	}
	return []pageRow{{cells: cells, detail: []string{about}, hints: []wm.Hint{{Action: "hub.use", Label: "open"}}, words: about,
		use: func(*cards.List) tea.Cmd { return open() }}}
}

// Row that adds a thing, the last of the things: its words and the mark of a row that opens
func addRow(kit *tui.Kit, group, words, about string, add func() tea.Cmd) pageRow {
	t := kit.Env.Theme
	return pageRow{group: group, cells: []string{words, render.Dim(t.Glyphs.Forward, t), ""}, detail: []string{about},
		hints: []wm.Hint{{Action: "hub.use", Label: "add"}}, words: "add new " + words, use: func(*cards.List) tea.Cmd { return add() }}
}

// Mark of a value changed from what applies without it, as option rows show it
func changed(kit *tui.Kit, own bool) string {
	if !own {
		return ""
	}
	if kit.Env.Theme.Plain {
		return render.Cool("*", kit.Env.Theme)
	}
	return render.Cool("●", kit.Env.Theme)
}

// Page of an area, the profile it shows and the job it opens with, from the argument the menu hands its screen
func pageArgument(argument string) (string, string) {
	name, job := profile.Split(argument)
	return name, strings.TrimSpace(job)
}

// Value as YAML text
func quoted(text string) string {
	if text == "" {
		return "null"
	}
	return yamlText(text)
}

// Value of a setting as a map of named values, nil for none
func groupOf(value string) map[string]any {
	var decoded map[string]any
	if yaml.Unmarshal([]byte(value), &decoded) != nil {
		return nil
	}
	return decoded
}

// Text as YAML
func yamlText(text string) string {
	encoded, _ := yaml.Marshal(text)
	return strings.TrimSpace(string(encoded))
}

// Text a YAML value holds, empty for null or anything else
func plain(text string) string {
	var held string
	if yaml.Unmarshal([]byte(text), &held) != nil {
		return ""
	}
	return held
}
