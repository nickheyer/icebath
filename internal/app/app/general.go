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
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// generalScreen is the screen ID for the General settings page.
const generalScreen = "general"

// atKeys opens General directly to keyboard shortcuts, optionally followed by a search query or action ID.
const atKeys = "keys"

// atSection focuses the first row in a sub-section folded into General (followed by the section key).
const atSection = "section:"

// firstOptions orders priority settings at the top of the General page.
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
			key := name
			if key == "" && kit != nil && kit.Env != nil && kit.Env.Settings != nil {
				key = scalar(kit.Env.Settings()[profileconfig.Active])
			}
			// Register sub-sections folded into General as searchable pages.
			return append(pages, kit.Remembered(generalScreen+":"+key, func() []tui.Page {
				listed, err := settings.List(kit.Env.Ctx, &configv1.ListRequest{Profile: name})
				if err != nil {
					return nil
				}
				folded := []tui.Page{}
				for _, section := range listed.GetSections() {
					if section.GetInto() == config.GeneralKey && section.GetKey() != appconfig.Key {
						// Sub-section settings are rows on the main page, so this entry does not need Keys.
						folded = append(folded, tui.Page{Title: section.GetTitle(), About: section.GetDescription(), Argument: atSection + section.GetKey()})
					}
				}
				return folded
			})...)
		},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, target := profile.Split(argument)
			g := &general{kit: kit, settings: settings, profile: name}
			return g.open(target)
		},
	}
}

// general manages the General settings view for a profile.
type general struct {
	kit      *tui.Kit
	settings configv1connect.ConfigServiceClient
	// profile targets a specific profile, or is empty to use the active profile.
	profile string
	hub     *cards.Hub
	root    *cards.List
	options *configapp.Rows
	loaded  bool
	err     error
	// changed caches total and customized shortcut counts keyed by keymap version.
	changed struct {
		ok           bool
		keys         uint64
		total, count int
	}
}

// generalRow represents a setting, the Shortcuts entry, or the Advanced entry.
type generalRow struct {
	setting  *configv1.Setting
	keys     bool
	advanced bool
}

// open builds the General list and optionally navigates to shortcuts or a sub-section after loading.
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

// load fetches General settings asynchronously, displays a busy indicator, and invokes then on completion.
func (g *general) load(then func() tea.Cmd) tea.Cmd {
	note := g.hub.Busy("Loading settings...")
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

// rows orders General and Keyboard settings, the Shortcuts link, folded section settings, and the Advanced row.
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

// group returns the section heading for a row, or empty for top-level General items.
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
		// Display total and customized shortcut counts.
		total, changed := g.keysChanged()
		summary := strs.Count(total, "shortcut")
		if changed > 0 {
			summary += ", " + strconv.Itoa(changed) + " changed"
		}
		return []string{"Shortcuts", render.Dim(t.Glyphs.Forward, t), render.Dim(summary, t)}
	}
	cells, _, _ := g.options.Advanced(config.GeneralKey)
	return cells
}

// keysChanged returns total and customized shortcut counts, cached by keymap version.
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

// detail returns the description lines for a setting row.
func (g *general) detail(r generalRow) []string {
	if r.setting != nil {
		return g.options.Detail(r.setting)
	}
	return nil
}

// facts returns metadata pairs for a row (setting facts or the /keys slash command).
func (g *general) facts(r generalRow) []render.Fact {
	if r.keys {
		return []render.Fact{{Label: "Command", Value: "/keys"}}
	}
	return g.options.Facts(r.setting)
}

// shortcuts pushes the keyboard shortcuts overlay, filtering or selecting by target.
func (g *general) shortcuts(target string) tea.Cmd {
	b := &bindings{kit: g.kit, settings: g.settings, hub: g.hub, refresh: g.root.Refresh}
	return b.push(target)
}
