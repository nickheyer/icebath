package app

import (
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// generalScreen is the screen ID for General, the main page in the General settings area
const generalScreen = "general"

// atKeys is the argument that opens General at the keyboard shortcuts. Words to search for, or the name of an action to select, can follow
// it
const atKeys = "keys"

// atSection is the argument prefix that opens General with the cursor on the first row in a section folded into General. The section key
// follows the prefix
const atSection = "section:"

// firstOptions lists the General options that a user usually sets first. The page shows them before the other options, in this order
var firstOptions = []string{config.Timezone, appconfig.Option}

func generalPage(settings configv1connect.ConfigServiceClient) tui.Screen {
	return tui.Screen{
		ID:    generalScreen,
		Group: tui.GroupApp,
		Order: 15,
		Title: "General",
		Short: "Change keyboard shortcuts and time zone",
		Usage: "[@profile] [keys [words to search]]",
		Area:  config.GeneralKey,
		Pages: func(kit *tui.Kit, name string) []tui.Page {
			pages := []tui.Page{{Title: "Shortcuts", About: "Keyboard shortcuts", Words: "keys keybindings record",
				Argument: atKeys, Keys: []string{appconfig.Keys}}}
			// Each section folded into General, such as Terminal windows, is also a page under General that a search finds by the section
			// title
			listed, err := settings.List(kit.Env.Ctx, &configv1.ListRequest{Profile: name})
			if err != nil {
				return pages
			}
			for _, section := range listed.GetSections() {
				if section.GetInto() == config.GeneralKey && section.GetKey() != appconfig.Key {
					// The section settings are rows on the main General page, which opens a setting that a search finds with its control in
					// focus, so this page has no Keys
					pages = append(pages, tui.Page{Title: section.GetTitle(), About: section.GetDescription(), Argument: atSection + section.GetKey()})
				}
			}
			return pages
		},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, target := profile.Split(argument)
			g := &general{kit: kit, settings: settings, profile: name}
			return g.open(target)
		},
	}
}

// general is the General page for one profile
type general struct {
	kit      *tui.Kit
	settings configv1connect.ConfigServiceClient
	// profile selects the profile that the page shows. Empty selects the profile in use
	profile string
	hub     *cards.Hub
	root    *cards.List
	options *configapp.Rows
	loaded  bool
	err     error
	// changed caches the counts for the Shortcuts row: the number of actions, the number of actions with keys other than their defaults,
	// and the key bindings version at the time of counting
	changed struct {
		ok           bool
		keys         uint64
		total, count int
	}
}

// generalRow is a row on the General page: an option, the row that opens the keyboard shortcuts, or the row that opens the advanced options
type generalRow struct {
	setting  *configv1.Setting
	keys     bool
	advanced bool
}

// open shows the first view: the time zone and the app keyboard options, the keyboard shortcuts row, and then the options from other
// sections that General shows, such as the terminal window options, under their section titles. With the keys argument, the shortcuts
// open over the page after it loads, searched for the words after keys or placed on the action that those words identify. With a section
// argument, the cursor moves to the first row in that section
func (g *general) open(target string) tea.Cmd {
	t := g.kit.Env.Theme
	var shown []generalRow
	g.root = cards.NewList(g.kit.Env, cards.ListSpec{
		Title:   "General",
		Glyph:   t.Glyphs.Settings,
		Key:     generalScreen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = g.rows()
			cells := make([][]string, len(shown))
			for i, r := range shown {
				cells[i] = g.cells(r)
			}
			return cells
		},
		Group:  func(i int) string { return g.group(shown[i]) },
		Detail: func(i int) []string { return g.detail(shown[i]) },
		Facts:  func(i int) []render.Fact { return g.facts(shown[i]) },
		Empty:  func() string { return tui.Waiting(g.loaded, g.err, "") },
		Free:   map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			if r := shown[i]; r.setting != nil {
				return g.options.Hints(r.setting)
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				switch r := shown[i]; {
				case r.setting != nil:
					return g.options.Change(r.setting)
				case r.keys:
					return g.shortcuts("")
				}
				if _, open, ok := g.options.Advanced(config.GeneralKey); ok {
					return open()
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := shown[i].setting; setting != nil {
					return g.options.Reset(l, setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return g.load(nil) },
		},
	})
	g.root.ToggleDetail()
	hub, cmd := g.kit.Show(generalScreen, g.root)
	g.hub = hub
	g.options = configapp.NewRows(g.kit, hub, g.settings, g.profile)
	g.options.Watch(g.root)
	return tea.Batch(cmd, g.load(func() tea.Cmd {
		if rest, ok := strings.CutPrefix(target, atKeys); ok && (rest == "" || strings.HasPrefix(rest, " ")) {
			return g.shortcuts(strings.TrimSpace(rest))
		}
		if key, ok := strings.CutPrefix(target, atSection); ok {
			for i, r := range g.rows() {
				if r.setting.GetSection() == key {
					g.root.Select(i)
					break
				}
			}
		}
		return nil
	}))
}

// load reads the option rows with a busy note in the page's foot until they are read, then runs then. A read that fails raises a toast
// with the reason.
func (g *general) load(then func() tea.Cmd) tea.Cmd {
	note := g.hub.Busy("Reading the settings...")
	return g.options.Load(func() tea.Cmd {
		g.hub.Over(note)
		g.loaded, g.err = true, g.options.Err()
		g.root.Refresh()
		if then == nil {
			return nil
		}
		return then()
	})
}

// rows lists the first view: the options a user sets first, the other General and Keyboard options, the keyboard shortcuts row, then the
// options from each other section that General shows, under the section title. The advanced options sit behind their own row, or among
// the other options when there are fewer than three advanced options or no everyday options
func (g *general) rows() []generalRow {
	everyday, rare := g.options.Section(config.GeneralKey)
	_, _, apart := g.options.Advanced(config.GeneralKey)
	if !apart {
		everyday = append(everyday, rare...)
	}
	own := func(setting *configv1.Setting) bool {
		return setting.GetSection() == config.GeneralKey || setting.GetSection() == appconfig.Key
	}
	rank := func(setting *configv1.Setting) int {
		if at := slices.Index(firstOptions, setting.GetKey()); at >= 0 {
			return at
		}
		return len(firstOptions)
	}
	var mine, theirs []*configv1.Setting
	for _, setting := range everyday {
		if own(setting) {
			mine = append(mine, setting)
		} else {
			theirs = append(theirs, setting)
		}
	}
	slices.SortStableFunc(mine, func(a, b *configv1.Setting) int { return rank(a) - rank(b) })
	var rows []generalRow
	for _, setting := range mine {
		rows = append(rows, generalRow{setting: setting})
	}
	rows = append(rows, generalRow{keys: true})
	for _, setting := range theirs {
		rows = append(rows, generalRow{setting: setting})
	}
	if apart {
		rows = append(rows, generalRow{advanced: true})
	}
	return rows
}

// group returns the heading for a row. The General and Keyboard options, the shortcuts row and the advanced options row have no heading,
// and an option from another section gets that section title
func (g *general) group(r generalRow) string {
	switch section := r.setting.GetSection(); {
	case r.setting == nil, section == config.GeneralKey, section == appconfig.Key:
		return ""
	default:
		return g.options.Info(section).GetTitle()
	}
}

func (g *general) cells(r generalRow) []string {
	t := g.kit.Env.Theme
	switch {
	case r.setting != nil:
		return g.options.Cells(r.setting)
	case r.keys:
		// The row counts the shortcuts that it opens, the same way a row that opens a section counts the section settings
		total, changed := g.keysChanged()
		said := strs.Count(total, "shortcut")
		if changed > 0 {
			said += ", " + strconv.Itoa(changed) + " changed"
		}
		return []string{"Shortcuts", render.Dim(t.Glyphs.Forward, t), render.Dim(said, t)}
	}
	cells, _, _ := g.options.Advanced(config.GeneralKey)
	return cells
}

// keysChanged returns the number of actions and the number of actions with keys other than their defaults. It counts again only after the
// key bindings change
func (g *general) keysChanged() (total, changed int) {
	bound := g.kit.Env.Keys
	if c := &g.changed; !c.ok || c.keys != bound.Version() {
		actions := bound.Actions()
		count := 0
		for _, action := range actions {
			if !bound.AtDefault(action.ID) {
				count++
			}
		}
		c.ok, c.keys, c.total, c.count = true, bound.Version(), len(actions), count
	}
	return g.changed.total, g.changed.count
}

// detail returns the detail lines about a row: a setting's lines, the way Settings shows them.
func (g *general) detail(r generalRow) []string {
	if r.setting != nil {
		return g.options.Detail(r.setting)
	}
	return nil
}

// facts returns the labeled values about a row: a setting's facts, or the shortcuts row's slash command.
func (g *general) facts(r generalRow) []render.Fact {
	if r.keys {
		return []render.Fact{{Label: "Command", Value: "/keys"}}
	}
	return g.options.Facts(r.setting)
}

// shortcuts opens the keyboard shortcuts over the page, searched for the words in target or placed on the action that target identifies
func (g *general) shortcuts(target string) tea.Cmd {
	b := &bindings{kit: g.kit, settings: g.settings, hub: g.hub, refresh: g.root.Refresh}
	return b.push(target)
}
