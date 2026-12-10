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

// pageRow describes a single row, detail pane content, and actions on a settings or list page.
type pageRow struct {
	// group is the section heading above the row (empty if ungrouped).
	group  string
	cells  []string
	detail []string
	// facts returns labeled metadata for the detail pane, or nil if none.
	facts func() []render.Fact
	hints []wm.Hint
	// words provides additional search terms beyond the row cells.
	words  string
	use    func(l *cards.List) tea.Cmd
	remove func(l *cards.List) tea.Cmd
	// move shifts the row up (-1) or down (1) in ordered lists, or nil if fixed.
	move func(l *cards.List, by int) tea.Cmd
}

// pageSpec configures a pageList, rebuilding rows when made changes or once per second.
type pageSpec struct {
	title, key string
	// intro returns static header lines, and status returns dynamic footer text.
	intro  func() []string
	status func() string
	rows   func() []pageRow
	empty  func() string
	// add runs on alt+n from any row, or nil if unsupported.
	add func() tea.Cmd
	// refresh reloads page data, or nil if unsupported.
	refresh func() tea.Cmd
	// made returns a change counter. pageList automatically combines theme, keymap, and language versions.
	made func() uint64
}

// pageMade captures all inputs that trigger a page rebuild.
type pageMade struct {
	made, keys, words uint64
	look              theme.ID
}

// pageKept caches the inputs and timestamp of the last page build.
type pageKept struct {
	made pageMade
	at   time.Time
	ok   bool
}

// stale reports whether the cached page must rebuild for now, updating the cache if true.
func (k *pageKept) stale(now pageMade) bool {
	if k.ok && k.made == now && time.Since(k.at) < time.Second {
		return false
	}
	k.made, k.at, k.ok = now, time.Now(), true
	return true
}

// pageList creates a configured cards.List for a settings or management page.
func pageList(kit *tui.Kit, spec pageSpec) *cards.List {
	var shown []pageRow
	// Reuse cached cells and intro lines while inputs remain unchanged.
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

// rowsMemo caches rendered table rows keyed by a state string.
type rowsMemo struct {
	key  string
	rows [][]string
}

// of returns cached rows for key, calling made only when key changes.
func (m *rowsMemo) of(key string, made func() [][]string) [][]string {
	if m.rows == nil || m.key != key {
		m.key, m.rows = key, made()
	}
	return m.rows
}

// dayLook returns a cache key covering theme name, serial, and current date.
func dayLook(t theme.Theme) string {
	return t.Name + " " + strconv.FormatUint(t.Serial, 10) + " " + time.Now().Format(time.DateOnly)
}

// readsOf returns the change counter for options, or 0 if nil.
func readsOf(options *configapp.Rows) uint64 {
	if options == nil {
		return 0
	}
	return options.Version()
}

// optionRow builds a pageRow for a config setting.
func optionRow(options *configapp.Rows, setting *configv1.Setting, group string) pageRow {
	return pageRow{group: group, cells: options.Cells(setting), detail: options.Detail(setting), hints: options.Hints(setting),
		facts: func() []render.Fact { return options.Facts(setting) },
		words: setting.GetDescription() + " " + setting.GetKey(),
		use:   func(*cards.List) tea.Cmd { return options.Change(setting) },
		remove: func(l *cards.List) tea.Cmd {
			return options.Reset(l, setting)
		}}
}

// optionRows converts non-nil settings into pageRows under group.
func optionRows(options *configapp.Rows, group string, settings ...*configv1.Setting) []pageRow {
	var rows []pageRow
	for _, setting := range settings {
		if setting != nil {
			rows = append(rows, optionRow(options, setting, group))
		}
	}
	return rows
}

// openRow builds a navigation row that opens a subpage.
func openRow(kit *tui.Kit, name, inside, about string, open func() tea.Cmd) pageRow {
	t := kit.Env.Theme
	return pageRow{cells: []string{name, render.Dim(t.Glyphs.Forward, t), render.Dim(inside, t)}, detail: []string{about},
		hints: []wm.Hint{{Action: "hub.use", Label: "open"}}, words: about, use: func(*cards.List) tea.Cmd { return open() }}
}

// advancedRow returns an Advanced settings row if ok is true, or nil otherwise.
func advancedRow(cells []string, open func() tea.Cmd, ok bool, about string) []pageRow {
	if !ok {
		return nil
	}
	return []pageRow{{cells: cells, detail: []string{about}, hints: []wm.Hint{{Action: "hub.use", Label: "open"}}, words: about,
		use: func(*cards.List) tea.Cmd { return open() }}}
}

// addRow builds an action row that adds a new item to group.
func addRow(kit *tui.Kit, group, words, about string, add func() tea.Cmd) pageRow {
	t := kit.Env.Theme
	return pageRow{group: group, cells: []string{words, render.Dim(t.Glyphs.Forward, t), ""}, detail: []string{about},
		hints: []wm.Hint{{Action: "hub.use", Label: "add"}}, words: "add new " + words, use: func(*cards.List) tea.Cmd { return add() }}
}

// changed returns the modified indicator glyph when own is true.
func changed(kit *tui.Kit, own bool) string {
	if !own {
		return ""
	}
	if kit.Env.Theme.Plain {
		return render.Cool("*", kit.Env.Theme)
	}
	return render.Cool("●", kit.Env.Theme)
}

// pageArgument splits a screen argument into profile name and job target.
func pageArgument(argument string) (string, string) {
	name, job := profile.Split(argument)
	return name, strings.TrimSpace(job)
}

// quoted encodes text as a YAML string, or "null" when empty.
func quoted(text string) string {
	if text == "" {
		return "null"
	}
	return yamlText(text)
}

// groupOf unmarshals a YAML setting value into a map, or returns nil.
func groupOf(value string) map[string]any {
	var decoded map[string]any
	if yaml.Unmarshal([]byte(value), &decoded) != nil {
		return nil
	}
	return decoded
}

// yamlText encodes text as a trimmed YAML string.
func yamlText(text string) string {
	encoded, _ := yaml.Marshal(text)
	return strings.TrimSpace(string(encoded))
}

// plain unmarshals a YAML string value, or returns "" if null or invalid.
func plain(text string) string {
	var held string
	if yaml.Unmarshal([]byte(text), &held) != nil {
		return ""
	}
	return held
}
