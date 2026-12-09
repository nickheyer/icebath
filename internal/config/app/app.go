package app

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/ansi"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const (
	// Settings is the settings menu screen. A section key as its argument opens that section, and any other words start a search
	Settings = "settings"
	// Edit is the screen that changes one setting. Its argument is the setting key, or the entry key for a single entry in a table setting
	Edit = "setting"
)

// fieldContext is the keymap context for the field where the user types a setting value.
const fieldContext = "settings.field"

var actions = []keys.Action{
	// The field types text, which uses ctrl+d
	{ID: "settings.default", Context: fieldContext, Label: "reset", Doc: "Reset the setting to its default", Default: []string{"ctrl+r"}},
}

// filesGroup is the area group that lists the settings files row.
const filesGroup = string(config.GroupApp)

// filesArea is the area ID for the settings files row. Section keys never take this value.
const filesArea = ":files"

// toggleAllArea is the area ID for the toggle row at the bottom of the Settings sidebar, which expands or collapses non-core areas.
const toggleAllArea = ":all"

// coreSettingsAreas are the essential daily-driver areas shown in the Settings sidebar by default.
// Other areas remain accessible via Search, direct commands, "More settings", or automatic promotion when changed.
var coreSettingsAreas = map[string]bool{
	"providers":     true,
	"agent":         true,
	"approvals":     true,
	"pause":         true,
	"tools":         true,
	"tools.mcp":     true,
	"skills":        true,
	"terminal":      true,
	"memory":        true,
	"delegation":    true,
	"sessions":      true,
	"general":       true,
	"theme":         true,
	"agent_display": true,
	"agent_working": true,
	"profiles":      true,
}

var (
	// Columns are the three option row columns: the setting name, a mark when the value is changed, and the value
	Columns = []render.Column{{}, {}, {Flex: 1}}
	// homeColumns lay out the area rows when they fill the menu: the area name, a summary of its values, and the count of changed settings
	homeColumns = []render.Column{{}, {Flex: 8, Rank: -1}, {Flex: 1, Right: true}}
	// foundColumns lay out search results: the section row columns, plus a right column with the count of changed settings in a found area
	foundColumns = []render.Column{{}, {}, {Flex: 1}, {Right: true}}
	// railColumns lay out the area rail on the left side of the menu, which shows only the area name
	railColumns = []render.Column{{}}
)

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := configv1connect.NewConfigServiceClient(conn)
	// Settings for the menu on screen. It is nil while no menu is on screen
	var live *settings
	// menu returns the settings for the profile menu: the live settings while the menu on screen shows that profile, and new settings
	// otherwise
	menu := func(kit *tui.Kit, named string) *settings {
		if live == nil || live.named != named || live.menu == nil || !kit.WM.ShowsOverlay(live.menu) {
			live = newSettings(kit, service, named)
		}
		return live
	}
	return []tui.Screen{
		{
			ID:      Settings,
			Group:   tui.GroupApp,
			Order:   10,
			Title:   "Settings",
			Short:   "Change how icebath and the agent work",
			Slash:   []string{"settings", "config", "preferences"},
			Usage:   "[@profile] [section or words to search for]",
			Actions: actions,
			Where:   map[string]string{fieldContext: "setting fields"},
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				name, target := profile.Split(argument)
				return menu(kit, name).open(target)
			},
			Menu: func(kit *tui.Kit, area, argument string) tea.Cmd {
				name, _ := profile.Split(argument)
				return menu(kit, name).area(area, argument)
			},
			Start: func(kit *tui.Kit) tea.Cmd { return newSettings(kit, service, "").learn() },
			Follows: map[string]func(*tui.Kit, string) tea.Cmd{
				// The window switched to another profile. Every view rereads the settings for the profile in use, and the open menu drops its
				// other pages so each page is built again when it comes on screen
				profileconfig.Active: func(kit *tui.Kit, _ string) tea.Cmd {
					held := listingOf(kit, "")
					if !held.loaded {
						return nil
					}
					var dropped tea.Cmd
					if live != nil && live.named == "" && live.menu != nil {
						dropped = live.menu.DropOthers()
					}
					return tea.Batch(dropped, newSettings(kit, service, "").read(nil))
				},
			},
		},
		{
			ID:    Edit,
			Short: "Change one setting",
			Open: func(kit *tui.Kit, argument string) tea.Cmd {
				name, key := profile.Split(argument)
				return menu(kit, name).one(key)
			},
		},
	}
}

// listings maps each app and profile to a listing. The menu and the option rows on every page for a profile share that listing, so every
// view sees and draws a change that any view saves.
var (
	listingsMu sync.Mutex
	listings   = map[listingKey]*listing{}
)

type listingKey struct {
	env     *cards.Env
	profile string
}

// listingOf returns the profile listing for the kit's app and makes the listing on first use.
func listingOf(kit *tui.Kit, profile string) *listing {
	listingsMu.Lock()
	defer listingsMu.Unlock()
	key := listingKey{kit.Env, profile}
	if held, ok := listings[key]; ok {
		return held
	}
	made := &listing{}
	listings[key] = made
	return made
}

// listing is the settings service listing for a profile. Every view that shows a part of the listing shares it.
type listing struct {
	groups   []*configv1.Group
	sections []*configv1.Section
	all      []*configv1.Setting
	// Sections by key
	byKey map[string]*configv1.Section
	// Covering setting keys by covered setting key. A covered setting sits beside the covering setting, and both share one row as one
	// choice
	covered map[string]string
	// Reports, by area key, whether a screen is the page for the area
	screened map[string]bool
	// Derived data that each settings read rebuilds, and the source for every drawn row
	index
	// Areas last sent to the kit
	told []tui.Area
	// Profile for the last settings read, which every pane shows
	profile string
	// Pages inside each area with a screen as its page, by area key, from each screen's last answer. pagesRev counts the times a screen
	// answered with different pages
	pages    map[string][]tui.Page
	pagesRev uint64
	// Reports whether an area search is active
	searching bool
	// State of the current page reading, which drops answers from an earlier reading: its generation, the areas with screens that it asks,
	// the areas that have answered, and the count of screens that have not answered. pagesOverdue reports whether the reading ran so long
	// that the next reading does not wait for it, pagesAgain whether another reading was requested while it ran, and pagesStale whether
	// the pages may differ from the last reading
	pagesGen     int
	pagesWanted  map[string]bool
	pagesRead    map[string]bool
	pagesPending int
	pagesOverdue bool
	pagesAgain   bool
	pagesStale   bool
	// Time of the first page request. For a while after that time, a search shows that it waits on a screen that never answered, and
	// after that the search stops showing the wait
	pagesSince time.Time
	// Count of saved changes, so a reading that overlapped a save runs again
	writes int
	// Tells the menu that the pages inside its areas may have changed. It runs after each settings read and each saved change, and it is
	// nil while there is no menu
	again func() tea.Cmd
	// Whether the settings are being read now, who waits for that reading, and who asked while it ran and so waits for one more
	reading         bool
	waiting, queued []asked
	loaded          bool
	err             error
	// When the settings were last read
	readAt time.Time
	// Lists that show settings, read again whenever the settings are read or one is saved
	views cards.Watched
}

// asked is a request to wait for a settings read: the settings with the views that show a read failure, the function that runs after
// the read, and whether that function also runs after a failed read, which a page that only waits for the read to end needs.
type asked struct {
	by     *settings
	then   func() tea.Cmd
	always bool
}

type settings struct {
	kit     *tui.Kit
	service configv1connect.ConfigServiceClient
	*listing
	// Profile for these settings. Empty means the profile in use
	named string
	// Hub for the views: a menu page, the menu area hub, or another screen's page that shows option rows
	hub *cards.Hub
	// The menu, its area list and the rows that the list shows. The menu and the area list are nil for option rows on another screen's
	// page
	menu  *cards.Menu
	areas *cards.List
	rows  []row
	// Arguments for the next area page builds, by area key
	args map[string]string
	// Setting controls that wait to open over an area page until its screen shows that page, by area key
	controls map[string]pending
	// Form where the user types a setting value. A refused value shows its error under the field
	typed *cards.Form
	// Area rows that the menu caches between draws, shared with the pages that the menu builds
	kept *menuRows
	// Reports whether a page requested its option rows before. The first request comes from the opening page, and the known settings
	// answer it
	opened bool
	// Whether all settings areas are expanded in the sidebar, and any directly opened non-core area pinned into view
	showAll bool
	pinned  string
}

// menuRows caches a menu's area rows between draws, each keyed by its source.
type menuRows struct {
	// Area rows and the rail width on the left side of the menu, cached with the settings revision, the read failure state, showAll and
	// pinned at the time of the listing
	home struct {
		ok      bool
		rev     uint64
		failed  bool
		showAll bool
		pinned  string
		rows    []row
		rail    int
	}
	// Every area search candidate before ranking: the rows with the lower-case title, words and kind for each row, cached with the settings
	// and page revisions at the time of gathering, and the settings files row that ends the results
	sought struct {
		ok            bool
		rev, pagesRev uint64
		rows          []row
		titles        []string
		abouts        []string
		kinds         []int
		files         row
	}
	// Last ranked search results and the query for them
	ranked struct {
		ok    bool
		query string
		rows  []row
	}
	// Drawn area list rows for each layout: filling the menu, as the left rail, and as search results
	wide, rail, found drawn
	// looking is the number of the busy note that says a search waits on pages, and zero while no search waits.
	looking int
}

// pending is a setting control that waits for its page to open: the setting key, and whether the user came straight to changing the
// setting, which closes the menu after the change.
type pending struct {
	key    string
	direct bool
	// Number of views on the area page hub after the screen pushed the page: the hub's first view, the pages above it, then the page
	// itself
	depth int
}

// Something a row does besides opening a section or changing a setting
type action struct {
	title, about string
	// Extra words that a search reads, and an ID that distinguishes the row from other found rows. A row with a unique kind has an empty
	// ID
	words, id string
	// Word on the button that does it
	verb string
	run  func() tea.Cmd
}

// row is a list row: a section to open, a setting to change, the advanced settings for a section, or another screen action.
type row struct {
	section *configv1.Section
	setting *configv1.Setting
	// Section with the advanced settings that the row opens
	advanced *configv1.Section
	act      *action
	// Titles for the sections above the row, shown before its name where rows from several sections share a list
	trail []string
}

func newSettings(kit *tui.Kit, service configv1connect.ConfigServiceClient, named string) *settings {
	return &settings{kit: kit, service: service, listing: listingOf(kit, named), named: named, args: map[string]string{}, controls: map[string]pending{},
		kept: &menuRows{}}
}

// The same settings with their views opening over another hub
func (s *settings) on(hub *cards.Hub) *settings {
	c := *s
	c.hub, c.typed, c.opened = hub, nil, false
	return &c
}

// heading returns the menu title. It includes the profile name when the menu opened on a named profile.
func (s *settings) heading() string {
	if s.named != "" {
		return "Settings · " + s.named
	}
	return "Settings"
}

// build makes the menu the first time: the areas under their group headings, the selected area's page beside them, and everything the
// search above them finds.
func (s *settings) build() {
	if s.menu != nil {
		return
	}
	t := s.kit.Env.Theme
	var list *cards.List
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   s.heading(),
		Glyph:   t.Glyphs.Settings,
		Key:     Settings,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		// The menu reads the pages inside the areas when it opens, so a search lists them at once. A search reads them again when it starts
		// after a settings read or change, because a change may add or rename a page
		Searched: func(l *cards.List, query string) tea.Cmd {
			s.searching = query != ""
			s.lookout()
			if query == "" {
				return nil
			}
			// The best hit, first in the result order, stays the current row while the words change
			l.Move(-len(s.rows))
			if s.pagesStale {
				return s.readPages()
			}
			return nil
		},
		Columns: homeColumns,
		// Search results use the section row columns, and the left rail shows only the area names
		Layout: func() []render.Column {
			switch {
			case list.Query() != "":
				return foundColumns
			case s.menu.Rail():
				return railColumns
			}
			return homeColumns
		},
		// The drawn rows are cached and returned unchanged while no row changes, so a frame that only moves a spinner beside the areas, or
		// the thousands of rows from a search, costs one lookup per row and no drawing
		Rows: func() [][]string {
			s.sync()
			searching := list.Query() != ""
			s.rows = s.home(searching)
			switch {
			case searching:
				return s.kept.found.table(s, s.rows)
			case s.menu.Rail():
				return s.kept.rail.table(s, s.rows)
			}
			return s.kept.wide.table(s, s.rows)
		},
		Group: func(i int) string { return s.groupOf(s.rows[i]) },
		Words: func(i int) string { return s.kept.found.words(s, s.rows[i]) },
		Detail: func(i int) []string {
			switch r := s.rows[i]; {
			case list.Query() != "":
				return s.kept.found.detail(s, r)
			case s.menu.Rail() || list.Shows(1):
				return nil
			default:
				return s.kept.wide.detail(s, r)
			}
		},
		Facts: func(i int) []render.Fact {
			if list.Query() == "" {
				return nil
			}
			return s.kept.found.facts(s, s.rows[i])
		},
		Empty: func() string { return tui.Waiting(s.loaded, s.err, "No settings yet.") },
		Free:  map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case list.Query() != "":
				return s.hints(s.rows, i)
			case i < 0:
				return nil
			case i < len(s.rows) && s.rows[i].act != nil && s.rows[i].act.id == toggleAllArea:
				return []wm.Hint{{Action: "hub.use", Label: s.rows[i].act.verb}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: s.areaActions(),
	})
	list.ToggleDetail()
	// Search results use the section row cells, and a found area uses the area list cells. The left rail shows only the area names, and the
	// full menu shows the values set in each area
	s.kept.found.make = func(r row) []string {
		if r.section != nil && r.section.GetArea() {
			return s.foundArea(r)
		}
		return append(s.cells(r), "")
	}
	s.kept.rail.make = func(r row) []string { return []string{s.name(r)} }
	s.kept.wide.make = s.homeCells
	s.areas = list
	s.views.Add(list)
	s.menu = cards.NewMenu(s.kit.Env, cards.MenuSpec{Key: Settings, Areas: list, Area: s.inHand, Page: s.page, Rail: s.rail}, s.kit.WM.Size)
	s.again = s.stale
	// A search result changes in place, over the found rows
	s.hub = s.menu.Home()
	// The menu lists the known areas before it shows, so it can go to one of those areas first
	list.Refresh()
}

// areaActions returns the enter, reset and reload actions for the area list. Enter opens an area or a search result, and changes a found
// setting in place.
func (s *settings) areaActions() map[string]func(*cards.List, int) tea.Cmd {
	acts := s.rowActions(&s.rows)
	change := acts["hub.use"]
	acts["hub.use"] = func(l *cards.List, i int) tea.Cmd {
		r := s.rows[i]
		switch {
		case l.Query() == "" && r.act != nil && r.act.id == toggleAllArea:
			return r.act.run()
		case l.Query() == "":
			return s.menu.Go(s.idOf(r), true)
		case r.section != nil:
			return s.reach(r.section.GetKey())
		case r.act != nil:
			return r.act.run()
		}
		// A setting that a screen page shows opens that page with the setting control over it
		if area := s.areaOf(s.section(r.setting.GetSection())); area != nil && s.mounted(area.GetKey()) {
			return s.toSetting(area.GetKey(), r.setting.GetKey(), false)
		}
		return change(l, i)
	}
	return acts
}

// idOf returns the area ID for an area list row, or an empty string when the row is not an area.
func (s *settings) idOf(r row) string {
	switch {
	case r.section != nil:
		return r.section.GetKey()
	case r.act != nil:
		if r.act.id != "" {
			return r.act.id
		}
		return filesArea
	}
	return ""
}

// inHand returns the area on the selected area list row. It returns an empty string during a search or on the sidebar expand toggle.
func (s *settings) inHand() string {
	if s.areas.Query() != "" {
		return ""
	}
	if i := s.areas.Index(); i >= 0 && i < len(s.rows) {
		if id := s.idOf(s.rows[i]); id != toggleAllArea {
			return id
		}
	}
	return ""
}

// rail returns the width of the longest area name or heading.
func (s *settings) rail() int {
	s.home(false)
	return s.kept.home.rail
}

// railOf returns the width of the longest name or heading among the rows.
func (s *settings) railOf(rows []row) int {
	n := 0
	for _, r := range rows {
		n = max(n, ansi.StringWidth(s.name(r)), ansi.StringWidth(lang.Upper(s.groupOf(r))))
	}
	return n
}

// page builds an area page: the screen made for the area, opened with the requested argument, otherwise the area settings list.
func (s *settings) page(id string) (*cards.Hub, tea.Cmd) {
	if id == filesArea {
		return s.filesPage()
	}
	argument := s.args[id]
	delete(s.args, id)
	if argument == "" {
		argument = profile.Join(s.named, "")
	}
	if hub, cmd, ok := s.kit.Mount(id, argument); ok {
		if waiting, ok := s.controls[id]; ok {
			delete(s.controls, id)
			control := func() tea.Cmd {
				setting := s.find(waiting.key)
				if setting == nil {
					return nil
				}
				cmd := s.on(hub).change(setting)
				if waiting.direct {
					s.menu.Direct()
				}
				return cmd
			}
			// The control opens over the page that the argument opens: at once when the screen already shows that page, otherwise after the
			// screen pushes that page and the pages above it
			return hub, tea.Batch(cmd, hub.At(waiting.depth, control))
		}
		return hub, cmd
	}
	section := s.section(id)
	if section == nil {
		return nil, nil
	}
	page := s.on(nil)
	list := page.sectionList(section)
	page.hub = s.kit.Hub(Settings+":"+id, list)
	return page.hub, nil
}

// mounted reports whether a screen is the page for the area.
func (s *settings) mounted(id string) bool { return s.screened[id] }

// show shows the menu and builds it first when needed.
func (s *settings) show() tea.Cmd {
	s.build()
	if s.kit.WM.ShowsOverlay(s.menu) {
		return nil
	}
	return tea.Batch(s.kit.WM.ShowOverlay(s.menu), s.readPages())
}

// open opens the menu at the target: a section opens on its area page, and any other words start a search. The sections known since the
// app started locate the target, so the menu goes there before it shows and never builds or shows another area page first. The settings
// are read again in the background and the rows follow them. A menu with no known sections shows a reading note and goes to the target
// after the read.
func (s *settings) open(target string) tea.Cmd {
	if s.screen(target) {
		return s.area(target, "")
	}
	s.build()
	if len(s.sections) == 0 {
		return tea.Batch(s.show(), s.read(func() tea.Cmd { return s.reach(target) }))
	}
	known := target == "" || s.section(target) != nil
	there := s.reach(target)
	return tea.Batch(there, s.show(), s.read(func() tea.Cmd {
		// A section made since the sections were last read is found only now
		if known || s.section(target) == nil {
			return nil
		}
		return s.reach(target)
	}))
}

// area opens the menu on the area with keyboard focus on its page, and builds the page again with the argument when the argument is set.
// The menu goes to the area before it shows, so it never builds or shows another area page first, and the settings are read again in the
// background. A screen page shows at once, and a section page shows the known settings and updates its rows after the read.
func (s *settings) area(id, argument string) tea.Cmd {
	s.build()
	if id != "" && id != s.pinned {
		s.pinned = id
		s.kept.home.ok = false
		s.areas.Refresh()
	}
	var drop tea.Cmd
	if _, rest := profile.Split(argument); rest != "" {
		s.args[id] = argument
		drop = s.menu.Drop(id)
	}
	there := tea.Batch(drop, s.menu.Go(id, true))
	screen := s.screen(id)
	return tea.Batch(there, s.show(), s.read(func() tea.Cmd {
		// A section unknown before the settings were read did not have a page to build, but it has a page now
		if screen || s.menu.Page(id) != nil {
			return nil
		}
		return tea.Batch(s.menu.Drop(id), s.menu.Go(id, true))
	}))
}

// screen reports whether a screen is the page for the area. The answer is known before the settings are read.
func (s *settings) screen(id string) bool {
	for _, screen := range s.kit.Screens() {
		if id != "" && screen.Area == id {
			return true
		}
	}
	return false
}

// one opens the way to change one setting: the menu on the setting's area with its control open over the page, and the menu closes after
// the change when the user did nothing else there. A setting that its page changes with its own view opens that page.
func (s *settings) one(key string) tea.Cmd {
	return s.ready(func() tea.Cmd {
		// A key matches a setting in any letter case, and a table key may contain a user-given name in its original spelling
		setting := s.find(key)
		for _, each := range s.all {
			if setting == nil && strings.EqualFold(each.GetKey(), key) {
				setting = each
			}
		}
		for _, table := range s.all {
			if setting == nil && table.GetKind() == configv1.Kind_KIND_TABLE &&
				strings.HasPrefix(strings.ToLower(key), strings.ToLower(table.GetKey())+".") {
				setting = table
			}
		}
		if setting == nil {
			return wm.Notify("There is no setting "+key+". Search /settings for it.", wm.Warn)
		}
		if cover := s.find(s.covered[setting.GetKey()]); cover != nil {
			setting = cover
		}
		s.build()
		// A setting that a screen page shows opens that page with the setting control over it. The menu goes to the area before it shows,
		// so it never builds or shows another area page first, and goes to the page inside the area after the area screen lists its pages
		if area := s.areaOf(s.section(setting.GetSection())); area != nil && s.mounted(area.GetKey()) && !setting.GetCustom() {
			id, named, kit := area.GetKey(), s.named, s.kit.Still()
			there := s.menu.Go(id, true)
			return tea.Batch(there, s.show(), tui.Async(func() func() tea.Cmd {
				var pages []tui.Page
				for _, screen := range kit.Screens() {
					if screen.Area == id && screen.Pages != nil {
						pages = append(pages, screen.Pages(kit, named)...)
					}
				}
				return func() tea.Cmd {
					s.keepPages(id, pages)
					return s.toSetting(id, setting.GetKey(), true)
				}
			}))
		}
		var cmds []tea.Cmd
		hub := s.menu.Home()
		if area := s.areaOf(s.section(setting.GetSection())); area != nil {
			cmds = append(cmds, s.menu.Go(area.GetKey(), true))
			if page := s.menu.Page(area.GetKey()); page != nil {
				hub = page
			}
		}
		if !setting.GetCustom() {
			cmds = append(cmds, hub.PopTo(hub.Root()), s.on(hub).change(setting))
			s.menu.Direct()
		}
		return tea.Batch(append(cmds, s.show())...)
	})
}

// readPages reads the pages inside the areas with screen pages, each screen separately off the UI thread so a slow screen never delays
// another. The earlier pages stay listed until a screen answers again. When it answers with other pages, they replace its old ones, and
// while a search lists them, the selected row stays selected. One reading runs at a time: a request during a reading reads the pages once
// more when it ends, however many requests arrived in the meantime.
func (s *settings) readPages() tea.Cmd {
	l := s.listing
	if l.pagesPending > 0 && !l.pagesOverdue {
		l.pagesAgain = true
		return nil
	}
	l.pagesGen++
	l.pagesPending, l.pagesOverdue, l.pagesAgain, l.pagesStale = 0, false, false, false
	gen, named, kit := l.pagesGen, s.named, s.kit.Still()
	if l.pages == nil {
		l.pages = map[string][]tui.Page{}
	}
	if l.pagesRead == nil {
		l.pagesRead, l.pagesSince = map[string]bool{}, time.Now()
	}
	l.pagesWanted = map[string]bool{}
	// Closed once every screen answered this reading, which ends the wait for a slow one early
	answered := make(chan struct{})
	var cmds []tea.Cmd
	for _, screen := range kit.Screens() {
		if screen.Area == "" || screen.Pages == nil {
			continue
		}
		l.pagesWanted[screen.Area] = true
		l.pagesPending++
		cmds = append(cmds, tui.Async(func() func() tea.Cmd {
			pages := screen.Pages(kit, named)
			return func() tea.Cmd {
				if gen != l.pagesGen {
					return nil
				}
				l.pagesPending--
				l.pagesRead[screen.Area] = true
				s.takePages(screen.Area, pages)
				s.lookout()
				if l.pagesPending == 0 {
					close(answered)
				}
				if l.pagesPending == 0 && l.pagesAgain {
					return s.readPages()
				}
				return nil
			}
		}))
	}
	if len(cmds) == 0 {
		return nil
	}
	// A screen that has not answered when the wait is over is no longer waited for: the busy note that says a search waits ends, and a
	// reading asked for in the meantime starts. Its answer is still taken should it come before the next reading starts. A reading every
	// screen answered ends the wait at once
	cmds = append(cmds, tui.Async(func() func() tea.Cmd {
		select {
		case <-time.After(pagesWait):
		case <-answered:
			return nil
		case <-kit.Env.Ctx.Done():
		}
		return func() tea.Cmd {
			s.lookout()
			if gen != l.pagesGen || l.pagesPending == 0 {
				return nil
			}
			l.pagesOverdue = true
			if l.pagesAgain {
				return s.readPages()
			}
			return nil
		}
	}))
	return tea.Batch(cmds...)
}

// takePages stores the pages that a screen returned for its area. A search finds new or changed pages after that, and an active search
// lists them at once while the selected row stays selected.
func (s *settings) takePages(area string, pages []tui.Page) {
	if s.areas == nil || s.areas.Query() == "" {
		s.keepPages(area, pages)
		return
	}
	var held row
	if i := s.areas.Index(); i >= 0 && i < len(s.rows) {
		held = s.rows[i]
	}
	if !s.keepPages(area, pages) {
		return
	}
	s.areas.Refresh()
	for i, r := range s.rows {
		if sameRow(r, held) {
			s.areas.Select(i)
		}
	}
}

// keepPages stores the pages that a screen returned for its area and reports whether they differ from its previous answer.
func (s *settings) keepPages(area string, pages []tui.Page) bool {
	if s.pages == nil {
		s.pages = map[string][]tui.Page{}
	}
	if had, answered := s.pages[area]; answered && samePages(had, pages) {
		return false
	}
	s.pages[area] = pages
	s.pagesRev++
	return true
}

// stale marks the pages inside the areas as possibly changed after a settings read or a saved change. An active search in the menu on
// screen reads them again at once, and otherwise the next search reads them when it starts, so a closed menu or a menu that lists only
// its areas reads nothing.
func (s *settings) stale() tea.Cmd {
	s.pagesStale = true
	if s.menu == nil || !s.searching || !s.kit.WM.ShowsOverlay(s.menu) {
		return nil
	}
	return s.readPages()
}

// pagesWait is how long a search shows that it waits on a screen that never answered.
const pagesWait = 5 * time.Second

// pagesWaiting reports whether a search is waiting for a screen that never answered, for a while after its pages were first requested. A
// screen that answered once keeps its last answer listed while it answers again.
func (s *settings) pagesWaiting() bool {
	if time.Since(s.pagesSince) > pagesWait {
		return false
	}
	for area := range s.pagesWanted {
		if !s.pagesRead[area] {
			return true
		}
	}
	return false
}

// lookout shows a busy note in the menu's foot while a search waits on pages that a screen has not answered yet, and ends the note when the
// search stops waiting.
func (s *settings) lookout() {
	if s.menu == nil {
		return
	}
	hub, k := s.menu.Home(), s.kept
	waits := s.areas != nil && s.areas.Query() != "" && s.pagesWaiting()
	switch {
	case waits && k.looking == 0:
		k.looking = hub.Busy("Looking for pages...")
	case !waits && k.looking != 0:
		hub.Over(k.looking)
		k.looking = 0
	}
}

// foundArea returns the cells for a found area: its title, a summary of its values, and at the right the count of changed settings in the
// area.
func (s *settings) foundArea(r row) []string {
	t := s.kit.Env.Theme
	badge := ""
	if n := s.changed(r.section.GetKey()); n > 0 {
		badge = render.Cool(strconv.Itoa(n)+" changed", t)
	}
	return []string{r.section.GetTitle(), render.Dim(t.Glyphs.Forward, t), render.Dim(r.section.GetDescription(), t), badge}
}

// search returns the rows that match the query in the order a user looks for them: the areas and sections, then the pages inside areas,
// then the settings. Inside each kind, a title equal to the query comes first, then a title that contains it, then a description that
// contains it, and the settings files row comes last. The candidates are gathered once per settings and page revision with the lower-case
// title and words that rank each row, and ranked once per query, so a search over thousands of settings ranks them again on each key
// without rewording any row.
func (s *settings) search(query string) []row {
	k := s.kept
	if g := &k.sought; !g.ok || g.rev != s.rev || g.pagesRev != s.pagesRev {
		rows := slices.Concat(s.found(""), s.pageRows())
		titles, abouts, kinds := make([]string, len(rows)), make([]string, len(rows)), make([]int, len(rows))
		for i, r := range rows {
			title, about := "", ""
			switch {
			case r.section != nil:
				title, about = r.section.GetTitle(), r.section.GetDescription()
			case r.act != nil:
				title, about = r.act.title, r.act.about
			case r.setting != nil:
				title, about = r.setting.GetTitle(), r.setting.GetDescription()
			}
			titles[i], abouts[i] = strings.ToLower(title), strings.ToLower(about)
			switch {
			case r.section != nil:
				kinds[i] = 0
			case r.act != nil && r.act.id != "":
				kinds[i] = 1
			case r.setting != nil:
				kinds[i] = 2
			default:
				kinds[i] = 3
			}
		}
		g.ok, g.rev, g.pagesRev, g.rows, g.titles, g.abouts, g.kinds = true, s.rev, s.pagesRev, rows, titles, abouts, kinds
		g.files = row{act: s.filesAction()}
		k.ranked.ok = false
	}
	query = strings.ToLower(strings.TrimSpace(query))
	if k.ranked.ok && k.ranked.query == query {
		return k.ranked.rows
	}
	g := &k.sought
	ranks, order := make([]int, len(g.rows)), make([]int, len(g.rows))
	for i := range g.rows {
		order[i] = i
		switch {
		case query == "" || g.titles[i] == query:
			ranks[i] = 0
		case strings.Contains(g.titles[i], query):
			ranks[i] = 1
		case strings.Contains(g.abouts[i], query):
			ranks[i] = 2
		default:
			ranks[i] = 3
		}
	}
	slices.SortStableFunc(order, func(a, b int) int {
		return cmp.Or(cmp.Compare(g.kinds[a], g.kinds[b]), cmp.Compare(ranks[a], ranks[b]))
	})
	rows := make([]row, 0, len(order)+1)
	for _, at := range order {
		rows = append(rows, g.rows[at])
	}
	k.ranked.ok, k.ranked.query, k.ranked.rows = true, query, append(rows, g.files)
	return k.ranked.rows
}

// pageRows returns the search rows for the pages inside the areas, which come after the areas and before the settings. Each row has a
// trail with its area title and the pages above it.
func (s *settings) pageRows() []row {
	var rows []row
	for _, section := range s.sections {
		for _, page := range s.pages[section.GetKey()] {
			// A page with no argument is the area's own page, found as the area itself
			if page.Argument == "" {
				continue
			}
			area, page := section.GetKey(), page
			trail := append([]string{section.GetTitle()}, page.Trail...)
			rows = append(rows, row{act: &action{title: page.Title, about: page.About, words: page.Words, id: "page:" + area + ":" + page.Argument,
				verb: "open", run: func() tea.Cmd { return s.openPage(area, page, "", false) }}, trail: trail})
		}
	}
	return rows
}

// openPage opens the area on the page with keyboard focus on it, and opens the control for the setting at key over the page after the
// screen shows the page. An empty key skips the control. direct reports whether the user came straight to changing the setting, which
// closes the menu after the change.
func (s *settings) openPage(area string, page tui.Page, key string, direct bool) tea.Cmd {
	if page.Argument == "" {
		cmds := []tea.Cmd{s.menu.Go(area, true)}
		if hub := s.menu.Page(area); hub != nil {
			cmds = append(cmds, hub.PopTo(hub.Root()))
			if setting := s.find(key); setting != nil {
				cmds = append(cmds, s.on(hub).change(setting))
				if direct {
					s.menu.Direct()
				}
			}
		}
		return tea.Batch(cmds...)
	}
	if key != "" {
		s.controls[area] = pending{key: key, direct: direct, depth: len(page.Trail) + 2}
	}
	s.args[area] = profile.Join(s.named, page.Argument)
	return tea.Batch(s.menu.Drop(area), s.menu.Go(area, true))
}

// toSetting opens the setting inside an area with a screen as its page: the inner page that shows the setting, with the setting control
// over that page, otherwise the area's own page with the control over it.
func (s *settings) toSetting(area, key string, direct bool) tea.Cmd {
	best, most := tui.Page{}, -1
	for _, page := range s.pages[area] {
		if n := closeness(page, key); n > most {
			best, most = page, n
		}
	}
	return s.openPage(area, best, key, direct)
}

// closeness reports how closely a page shows the setting at key: the length of the page key prefix that covers the setting, or more than
// any prefix when the page lists the setting key itself, so a service page wins over the page for the part that contains the service. It
// returns -1 when the page does not show the setting.
func closeness(page tui.Page, key string) int {
	key = strings.ToLower(key)
	most := -1
	for _, each := range page.Keys {
		each = strings.ToLower(each)
		switch {
		case each == key:
			return len(key) + 1
		case strings.HasSuffix(each, ".") && strings.HasPrefix(key, each):
			most = max(most, len(each))
		}
	}
	return most
}

// reach opens the menu target: a section opens on its area page with the sections between them opened, and any other words start a search.
func (s *settings) reach(target string) tea.Cmd {
	if target == "" {
		return nil
	}
	section := s.section(target)
	area := s.areaOf(section)
	if area == nil {
		return s.menu.Search(target)
	}
	if area.GetKey() != s.pinned {
		s.pinned = area.GetKey()
		s.kept.home.ok = false
		if s.areas != nil {
			s.areas.Refresh()
		}
	}
	cmds := []tea.Cmd{s.menu.Go(area.GetKey(), true)}
	page := s.menu.Page(area.GetKey())
	if page == nil || s.mounted(area.GetKey()) {
		return cmds[0]
	}
	cmds = append(cmds, page.PopTo(page.Root()))
	at := s.on(page)
	for _, inside := range s.chain(section, area) {
		cmds = append(cmds, at.enter(inside))
	}
	return tea.Batch(cmds...)
}

// chain returns the sections from the section just below the area down to the given section, in the order a user opens them. It skips
// each section with settings that go into another section.
func (s *settings) chain(section, area *configv1.Section) []*configv1.Section {
	var chain []*configv1.Section
	for at := section; at != nil && at.GetKey() != area.GetKey(); at = s.section(s.up(at)) {
		if at.GetInto() == "" {
			chain = append([]*configv1.Section{at}, chain...)
		}
	}
	return chain
}

// Runs then once the settings are read: at once when they were, otherwise after reading them
func (s *settings) ready(then func() tea.Cmd) tea.Cmd {
	if s.loaded && s.err == nil {
		return then()
	}
	return s.read(then)
}

// read reads every setting again, refreshes the lists that show them and sends the areas to the kit, then runs then. One reading runs at
// a time for a profile, regardless of the caller. A request that arrives during a reading starts one more reading when it ends, shared by
// every request that arrived meanwhile, so each caller gets a reading that began after its request, and a row of pages that all ask at
// once costs two readings, not one reading per page.
func (s *settings) read(then func() tea.Cmd) tea.Cmd { return s.await(asked{by: s, then: then}) }

// await queues the caller for one more reading when a reading is active, and otherwise starts a reading for the caller.
func (s *settings) await(waits asked) tea.Cmd {
	l := s.listing
	if l.reading {
		l.queued = append(l.queued, waits)
		return nil
	}
	l.reading = true
	l.waiting = append(l.waiting, waits)
	return s.fetch()
}

// fetch reads every setting for the waiting callers, then again for the callers that asked during the read.
func (s *settings) fetch() tea.Cmd {
	l := s.listing
	writes := l.writes
	return tui.Async(func() func() tea.Cmd {
		response, err := s.service.List(s.kit.Env.Ctx, &configv1.ListRequest{Profile: s.named, Entries: true})
		return func() tea.Cmd {
			// A change saved during the read may be missing from the result, so the settings are read again, and that read also answers the
			// callers that asked meanwhile
			if err == nil && l.writes != writes {
				l.waiting, l.queued = append(l.waiting, l.queued...), nil
				return s.fetch()
			}
			l.err, l.loaded = err, true
			if err == nil {
				l.readAt = time.Now()
				s.take(response)
			}
			l.views.Refresh()
			waiting := l.waiting
			l.waiting, l.reading = nil, false
			var cmds []tea.Cmd
			if err == nil && l.again != nil {
				cmds = append(cmds, l.again())
			}
			for _, each := range waiting {
				if each.then != nil && (err == nil || each.always) {
					cmds = append(cmds, each.then())
				}
			}
			if err != nil {
				cmds = append(cmds, unread(waiting, lang.Reason(err)))
			}
			if queued := l.queued; len(queued) > 0 && !l.reading {
				l.queued, l.waiting, l.reading = nil, queued, true
				cmds = append(cmds, queued[0].by.fetch())
			}
			return tea.Batch(cmds...)
		}
	})
}

// unread raises one toast with the reason that the settings could not be read, however many views waited for them, and ends the busy note
// under each waiting hub.
func unread(waiting []asked, why string) tea.Cmd {
	for _, each := range waiting {
		if hub := each.by.hub; hub != nil {
			hub.Quiet()
		}
	}
	return wm.Notify(why, wm.Error)
}

// learn reads the settings once when the app starts, so the palette lists the areas.
func (s *settings) learn() tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		response, err := s.service.List(s.kit.Env.Ctx, &configv1.ListRequest{})
		return func() tea.Cmd {
			if err == nil {
				s.take(response)
			}
			return nil
		}
	})
}

// take stores the service listing, rebuilds the row index, and sends the areas to the kit.
func (s *settings) take(response *configv1.ListResponse) {
	s.groups, s.sections, s.all, s.profile = response.GetGroups(), response.GetSections(), response.GetSettings(), response.GetProfile()
	s.reindex()
	s.tell()
}

// tell sends the menu areas to the kit for the palette when they differ from the areas sent last.
func (s *settings) tell() {
	var areas []tui.Area
	for _, r := range s.allListed() {
		about := ""
		switch {
		case r.section != nil:
			about = r.section.GetDescription()
		case r.act != nil:
			about = r.act.about
		}
		areas = append(areas, tui.Area{ID: s.idOf(r), Title: s.name(r), Group: s.groupOf(r), About: about})
	}
	if !slices.Equal(areas, s.told) {
		s.told = areas
		s.kit.Areas(areas)
	}
	s.screensAt = s.kit.Changes()
}

// home returns the area rows: the areas with something to change or a page made for them, in their groups, with the settings files row
// in the app group. During a search it returns every searchable row instead. The area rows are listed once per settings revision.
func (s *settings) home(searching bool) []row {
	if searching {
		query := ""
		if s.areas != nil {
			query = s.areas.Query()
		}
		return s.search(query)
	}
	k := &s.kept.home
	if failed := s.err != nil; !k.ok || k.rev != s.rev || k.failed != failed || k.showAll != s.showAll || k.pinned != s.pinned {
		k.ok, k.rev, k.failed, k.showAll, k.pinned = true, s.rev, failed, s.showAll, s.pinned
		k.rows = s.listed()
		k.rail = s.railOf(k.rows)
	}
	return k.rows
}

// allListed returns every visible area row in group order with the settings files row, excluding sidebar toggle controls.
func (s *settings) allListed() []row {
	// Until a section is known, the menu has no rows and shows a reading note, so no row is selected and no page shows meanwhile
	if len(s.sections) == 0 && s.err == nil {
		return nil
	}
	var rows []row
	for _, section := range s.sections {
		if section.GetArea() && s.holds(section.GetKey()) {
			rows = append(rows, row{section: section})
		}
	}
	at := len(rows)
	for i, r := range rows {
		if r.section.GetGroup() == filesGroup {
			at = i + 1
		}
	}
	return slices.Insert(rows, at, row{act: s.filesAction()})
}

// listed returns the visible area rows for the sidebar: core areas plus any modified or pinned areas when collapsed, or all areas when
// expanded.
func (s *settings) listed() []row {
	all := s.allListed()
	if len(all) == 0 {
		return nil
	}
	var rows []row
	hidden, nonCore := 0, 0
	for _, r := range all {
		if r.section == nil {
			rows = append(rows, r)
			continue
		}
		key := r.section.GetKey()
		if !coreSettingsAreas[key] {
			nonCore++
		}
		if s.showAll || coreSettingsAreas[key] || s.changed(key) > 0 || key == s.pinned {
			rows = append(rows, r)
		} else {
			hidden++
		}
	}
	if !s.showAll && hidden > 0 {
		rows = append(rows, row{act: s.toggleAllAction(false, hidden)})
	} else if s.showAll && nonCore > 0 {
		rows = append(rows, row{act: s.toggleAllAction(true, nonCore)})
	}
	return rows
}

func (s *settings) toggleAllAction(expanded bool, count int) *action {
	title, about, verb := "More settings", fmt.Sprintf("Show %d more areas", count), "show"
	if expanded {
		title, about, verb = "Fewer settings", "Show essential settings only", "hide"
	}
	return &action{
		id:    toggleAllArea,
		title: title,
		about: about,
		verb:  verb,
		run: func() tea.Cmd {
			s.showAll = !s.showAll
			s.kept.home.ok = false
			if s.areas != nil {
				s.areas.Refresh()
			}
			return nil
		},
	}
}

// filesAction returns the settings files row action, which opens the files page.
func (s *settings) filesAction() *action {
	return &action{title: "Settings files", about: "Edit settings and API keys", verb: "open",
		run: func() tea.Cmd { return s.menu.Go(filesArea, true) }}
}

// groupOf returns the group heading for an area list row.
func (s *settings) groupOf(r row) string {
	id := filesGroup
	switch {
	case r.section != nil:
		id = r.section.GetGroup()
	case r.act != nil && r.act.id == toggleAllArea:
		id = string(config.GroupMore)
	}
	for _, group := range s.groups {
		if group.GetId() == id {
			return group.GetTitle()
		}
	}
	return ""
}

// homeCells returns the cells for an area row when the areas fill the menu: its name, a summary of its values, and the count of changed
// settings in the area.
func (s *settings) homeCells(r row) []string {
	t := s.kit.Env.Theme
	switch {
	case r.section != nil:
		badge := ""
		if n := s.changed(r.section.GetKey()); n > 0 {
			badge = render.Cool(strconv.Itoa(n)+" changed", t)
		}
		return []string{r.section.GetTitle(), render.Dim(r.section.GetDescription(), t), badge}
	case r.act != nil:
		return []string{r.act.title, render.Dim(r.act.about, t), ""}
	}
	return []string{s.name(r), "", ""}
}

func (s *settings) section(key string) *configv1.Section {
	return s.byKey[key]
}

func (s *settings) find(key string) *configv1.Setting {
	if key == "" {
		return nil
	}
	if at, listed := s.where[key]; listed {
		return s.all[at]
	}
	return nil
}

// up returns the key for the section that lists a section in the menu: the area that receives its settings, an empty string for an area,
// otherwise the parent section for its key.
func (s *settings) up(section *configv1.Section) string {
	switch {
	case section.GetInto() != "":
		return section.GetInto()
	case section.GetArea():
		return ""
	}
	return section.GetParent()
}

// areaOf returns the menu area that contains a section, or nil when the section has no area.
func (s *settings) areaOf(section *configv1.Section) *configv1.Section {
	if section == nil {
		return nil
	}
	if area, listed := s.areaBy[section.GetKey()]; listed {
		return area
	}
	return s.climb(section)
}

// fail raises a failure toast through the hub, or directly when the settings have no hub.
func (s *settings) fail(text string) tea.Cmd {
	if s.hub == nil {
		return wm.Notify(text, wm.Error)
	}
	return s.hub.Fail(text)
}

// done raises a toast for finished work through the hub, or directly when the settings have no hub.
func (s *settings) done(text string) tea.Cmd {
	if s.hub == nil {
		return wm.Notify(text, wm.Success)
	}
	return s.hub.Done(text)
}

func decode(value string) any {
	var decoded any
	if yaml.Unmarshal([]byte(value), &decoded) != nil {
		return nil
	}
	return decoded
}
