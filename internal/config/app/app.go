package app

import (
	"cmp"
	"context"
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
	// Settings opens the settings menu screen. Passing a section key opens that section; other text starts a search.
	Settings = "settings"
	// Edit opens a single-setting editor for a setting key or table entry key.
	Edit = "setting"
)

// fieldContext is the keymap context for the field where the user types a setting value.
const fieldContext = "settings.field"

var actions = []keys.Action{
	// ctrl+d deletes text in the field.
	{ID: "settings.default", Context: fieldContext, Label: "reset", Doc: "Reset the setting to its default", Default: []string{"ctrl+r"}},
}

// filesGroup is the area group that lists the settings files row.
const filesGroup = string(config.GroupApp)

// filesArea is the area ID for the settings files row. Section keys never take this value.
const filesArea = ":files"

// toggleAllArea is the area ID for the toggle row at the bottom of the Settings sidebar, which expands or collapses non-core areas.
const toggleAllArea = ":all"

// coreArea reports whether key is one of the essential daily-driver areas shown in the Settings sidebar by default.
// Other areas remain accessible via Search, direct commands, "More settings", or automatic promotion when changed.
func coreArea(key string) bool {
	switch key {
	case "providers", "agent", "approvals", "pause", "tools", "tools.mcp", "skills", "terminal", "memory", "delegation", "sessions", "general",
		"theme", "agent_display", "agent_working", "profiles":
		return true
	}
	return false
}

var (
	// columns defines the three option row columns: title, changed mark, and formatted value.
	Columns = []render.Column{{}, {}, {Flex: 1}}
	// homeColumns defines the full-width area row layout: title, value summary, and changed count.
	homeColumns = []render.Column{{}, {Flex: 8, Rank: -1}, {Flex: 1, Right: true}}
	// foundColumns defines the search result layout: section row columns plus a changed-count column.
	foundColumns = []render.Column{{}, {}, {Flex: 1}, {Right: true}}
	// railColumns defines the left navigation rail layout showing only area names.
	railColumns = []render.Column{{}}
)

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := configv1connect.NewConfigServiceClient(conn)
	// Active settings for the open menu, or nil when closed.
	var live *settings
	// menu returns active settings if the open menu shows that profile, otherwise new settings.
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
				// Profile switched: reload settings across all views and drop cached menu pages so each rebuilds on focus.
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

// listings maps each app and profile to a shared setting listing so saved edits appear across all views.
// Both maps are made on their first write under listingsMu.
var (
	listingsMu  sync.Mutex
	listings    map[listingKey]*listing
	watchedEnvs map[*cards.Env]chan struct{}
)

// listingKey identifies one profile listing within one app run.
type listingKey struct {
	env     *cards.Env
	profile string
}

// listingOf returns the profile listing for the app, creating it on first use and evicting it when the run context ends.
func listingOf(kit *tui.Kit, profile string) *listing {
	listingsMu.Lock()
	defer listingsMu.Unlock()
	env := kit.Env
	key := listingKey{env, profile}
	if held, ok := listings[key]; ok {
		return held
	}
	if env != nil && env.Ctx != nil && watchedEnvs[env] == nil {
		evicted := make(chan struct{})
		if watchedEnvs == nil {
			watchedEnvs = map[*cards.Env]chan struct{}{}
		}
		watchedEnvs[env] = evicted
		_ = context.AfterFunc(env.Ctx, func() {
			listingsMu.Lock()
			delete(watchedEnvs, env)
			for k := range listings {
				if k.env == env {
					delete(listings, k)
				}
			}
			listingsMu.Unlock()
			close(evicted)
		})
	}
	made := &listing{}
	if listings == nil {
		listings = map[listingKey]*listing{}
	}
	listings[key] = made
	return made
}

// listing caches the settings service listing for one profile and shares it across views.
type listing struct {
	groups   []*configv1.Group
	sections []*configv1.Section
	all      []*configv1.Setting
	// Sections by key
	byKey map[string]*configv1.Section
	// Maps covered setting keys to their covering picker setting so both share one row.
	covered map[string]string
	// Maps area keys to whether a custom screen renders that area.
	screened map[string]bool
	// Derived revision snapshot rebuilt on each settings read.
	index
	// Areas last sent to the kit.
	told []tui.Area
	// Profile for the last settings read, which every pane shows
	profile string
	// Subpages returned by area screens keyed by area ID; pagesRev increments whenever page lists change.
	pages    map[string][]tui.Page
	pagesRev uint64
	// Reports whether an area search is active
	searching bool
	// Active page-scan generation tracking asked and answered areas, pending screen count, timeout, queue, and staleness flags.
	pagesGen     int
	pagesWanted  map[string]bool
	pagesRead    map[string]bool
	pagesPending int
	pagesOverdue bool
	pagesAgain   bool
	pagesStale   bool
	// Timestamp of the first pending page request; searches display a loading hint until pagesWait elapses.
	pagesSince time.Time
	// Revision count of saved changes so reads overlapping a save re-run.
	writes int
	// Notifies the active menu that area subpages may have changed after a read or save (nil when closed).
	again func() tea.Cmd
	// In-flight read state plus callbacks waiting on the current read or queued for the next read.
	reading         bool
	waiting, queued []asked
	loaded          bool
	err             error
	// When the settings were last read
	readAt time.Time
	// Registered lists to refresh whenever settings are read or saved.
	views cards.Watched
}

// asked represents a callback queued for a settings read, including its view target and whether to run on failure.
type asked struct {
	by     *settings
	then   func() tea.Cmd
	always bool
}

type settings struct {
	kit     *tui.Kit
	service configv1connect.ConfigServiceClient
	*listing
	// Active profile for these settings; empty means the current default profile.
	named string
	// Hub hosting setting controls: a menu page, area hub, or external screen page.
	hub *cards.Hub
	// Menu card, area list, and cached rows (nil when embedded as option rows on another screen).
	menu  *cards.Menu
	areas *cards.List
	rows  []row
	// Arguments for the next area page builds, by area key
	args map[string]string
	// Setting controls queued to open once the target area page mounts, keyed by area ID.
	controls map[string]pending
	// Active single-value edit form displaying validation errors inline under the field.
	typed *cards.Form
	// Cached area rows shared across draws and menu pages.
	kept *menuRows
	// Tracks whether a page has already requested its option rows so initial opens use cached settings.
	opened bool
	// Whether all settings areas are expanded in the sidebar, and any directly opened non-core area pinned into view
	showAll bool
	pinned  string
}

// menuRows caches a menu's area rows between draws, each keyed by its source.
type menuRows struct {
	// Cached area rows and left-rail width keyed by settings version, read status, showAll, and pinned area.
	home struct {
		ok      bool
		rev     uint64
		failed  bool
		showAll bool
		pinned  string
		rows    []row
		rail    int
	}
	// Unranked search index of areas, subpages, and settings cached by settings and page revision.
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
	// looking holds the active busy-indicator ID while search waits for subpages, or 0 when idle.
	looking int
}

// pending queues a setting control to open once its target page renders; direct closes the menu after saving.
type pending struct {
	key    string
	direct bool
	// Stack depth on the area hub after the screen pushed the page.
	depth int
}

// Custom action triggered by a row besides opening a section or editing a setting.
type action struct {
	title, about string
	// Extra search terms and deduplication ID for action rows.
	words, id string
	// Action hint verb shown for the row.
	verb string
	run  func() tea.Cmd
}

// row represents a section, setting, advanced-settings group, or custom action in a list.
type row struct {
	section *configv1.Section
	setting *configv1.Setting
	// Target section for an advanced-settings row.
	advanced *configv1.Section
	act      *action
	// Parent section breadcrumb titles shown when rows from multiple sections share a list.
	trail []string
}

func newSettings(kit *tui.Kit, service configv1connect.ConfigServiceClient, named string) *settings {
	return &settings{kit: kit, service: service, listing: listingOf(kit, named), named: named, args: map[string]string{}, controls: map[string]pending{},
		kept: &menuRows{}}
}

// Returns a view of these settings targeting a different hub.
func (s *settings) on(hub *cards.Hub) *settings {
	c := *s
	c.hub, c.typed, c.opened = hub, nil, false
	return &c
}

// heading returns the menu title, including the active profile name when set.
func (s *settings) heading() string {
	if s.named != "" {
		return "Settings · " + s.named
	}
	return "Settings"
}

// build constructs the Settings menu layout: grouped areas, the selected area's pane, and search results.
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
		// Preload area subpages when opening and refresh stale pages when searching.
		Searched: func(l *cards.List, query string) tea.Cmd {
			s.searching = query != ""
			s.lookout()
			if query == "" {
				return nil
			}
			// Keep the top-ranked search result selected as the query changes.
			l.Move(-len(s.rows))
			if s.pagesStale {
				return s.readPages()
			}
			return nil
		},
		Columns: homeColumns,
		// Search results use section row columns; the left rail shows only area names.
		Layout: func() []render.Column {
			switch {
			case list.Query() != "":
				return foundColumns
			case s.menu.Rail():
				return railColumns
			}
			return homeColumns
		},
		// Cache rendered rows per revision so spinner ticks and large search lists avoid redundant formatting.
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
			r := s.rows[i]
			if list.Query() != "" {
				return append(slices.Clone(s.kept.found.facts(s, r)), rowMetaFacts(r)...)
			}
			if s.menu.Rail() || list.Shows(1) {
				return nil
			}
			return rowMetaFacts(r)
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
	// Search results use section or area cells; the sidebar rail shows only area names, while the full menu includes area summaries.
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
	// Search results edit directly in place over the list.
	s.hub = s.menu.Home()
	// Populate known areas before presenting the menu so initial selection works immediately.
	list.Refresh()
}

// areaActions configures enter, reset, and refresh handlers for the area list.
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
		// Open custom screen settings on their owning page with the setting control stacked above it.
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

// page builds the custom screen or standard settings list for an area.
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
			// Open the queued setting control once the target page finishes mounting.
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

// open opens the menu at a section key or starts a search, using known sections to land on the target page immediately while refreshing in the background.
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
		// Navigate once newly discovered sections arrive from the refresh.
		if known || s.section(target) == nil {
			return nil
		}
		return s.reach(target)
	}))
}

// area opens and focuses the given area ID (rebuilding with argument if non-empty) while refreshing settings in the background.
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
		// Rebuild the menu once previously unknown sections load.
		if screen || s.menu.Page(id) != nil {
			return nil
		}
		return tea.Batch(s.menu.Drop(id), s.menu.Go(id, true))
	}))
}

// screen reports whether a custom screen owns the area.
func (s *settings) screen(id string) bool {
	for _, screen := range s.kit.Screens() {
		if id != "" && screen.Area == id {
			return true
		}
	}
	return false
}

// one opens the editor for a setting on its area page, closing the menu after saving when launched directly.
func (s *settings) one(key string) tea.Cmd {
	return s.ready(func() tea.Cmd {
		// Match setting keys case-insensitively while preserving user-provided casing in table entry keys.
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
			return wm.Notify("Setting "+key+" was not found. Search /settings for it.", wm.Warn)
		}
		if cover := s.find(s.covered[setting.GetKey()]); cover != nil {
			setting = cover
		}
		s.build()
		// Open custom-screen settings on the specific subpage that hosts them, then present the control above it.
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

// readPages refreshes custom screen subpages concurrently off the UI thread, keeping previous results until updated and coalescing overlapping requests.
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
	// Closed once every screen replies to finish the timeout wait early.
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
	// Mark timed-out scans overdue so queued searches can proceed without blocking on slow screens.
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

// takePages stores returned screen subpages for an area and refreshes any active search results.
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

// keepPages updates cached screen subpages for an area and reports whether they changed.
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

// stale invalidates cached area subpages after a read or save, refreshing immediately only when search is active.
func (s *settings) stale() tea.Cmd {
	s.pagesStale = true
	if s.menu == nil || !s.searching || !s.kit.WM.ShowsOverlay(s.menu) {
		return nil
	}
	return s.readPages()
}

// pagesWait bounds how long search displays a loading indicator for slow screens.
const pagesWait = 5 * time.Second

// pagesWaiting reports whether search should still show a loading hint for unanswered screens.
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

// lookout displays or clears the search footer busy indicator while waiting on screen subpages.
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

// foundArea returns search cells for an area: title, summary, and modified count.
func (s *settings) foundArea(r row) []string {
	t := s.kit.Env.Theme
	badge := ""
	if n := s.changed(r.section.GetKey()); n > 0 {
		badge = render.Cool(strconv.Itoa(n)+" changed", t)
	}
	return []string{r.section.GetTitle(), render.Dim(t.Glyphs.Forward, t), render.Dim(r.section.GetDescription(), t), badge}
}

// search ranks areas/sections, subpages, and settings by exact title, title substring, and description match using a cached candidate index.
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

// pageRows returns searchable rows for area subpages with breadcrumb trails.
func (s *settings) pageRows() []row {
	var rows []row
	for _, section := range s.sections {
		for _, page := range s.pages[section.GetKey()] {
			// Empty-argument pages represent the top-level area row itself.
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

// openPage navigates to a subpage and optionally opens the control for key; direct closes the menu after saving.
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

// toSetting opens the closest matching subpage (or area root) for key with its control stacked above it.
func (s *settings) toSetting(area, key string, direct bool) tea.Cmd {
	best, most := tui.Page{}, -1
	for _, page := range s.pages[area] {
		if n := closeness(page, key); n > most {
			best, most = page, n
		}
	}
	return s.openPage(area, best, key, direct)
}

// closeness scores how well a page matches key (exact key beats prefix matches, -1 if unrelated).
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

// reach opens a section by navigating its ancestor path, or starts a search for any other query.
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

// chain returns the section ancestry from below the area root down to section, skipping redirected sections.
func (s *settings) chain(section, area *configv1.Section) []*configv1.Section {
	var chain []*configv1.Section
	for at := section; at != nil && at.GetKey() != area.GetKey(); at = s.section(s.up(at)) {
		if at.GetInto() == "" {
			chain = append([]*configv1.Section{at}, chain...)
		}
	}
	return chain
}

// Runs then immediately if loaded, otherwise after the current read finishes.
func (s *settings) ready(then func() tea.Cmd) tea.Cmd {
	if s.loaded && s.err == nil {
		return then()
	}
	return s.read(then)
}

// read reloads settings for the profile, refreshes watching lists, updates kit areas, and coalesces concurrent callers into at most one follow-up read.
func (s *settings) read(then func() tea.Cmd) tea.Cmd { return s.await(asked{by: s, then: then}) }

// await queues a caller for the next read when one is active, or begins a new read.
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

// fetch executes a settings read for waiting callers and loops once more if new requests arrived in the meantime.
func (s *settings) fetch() tea.Cmd {
	l := s.listing
	writes := l.writes
	return tui.Async(func() func() tea.Cmd {
		response, err := s.service.List(s.kit.Env.Ctx, &configv1.ListRequest{Profile: s.named, Entries: true})
		return func() tea.Cmd {
			// Re-read if a save overlapped this read so callers see the saved change.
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

// unread shows a single error toast for a failed read and clears waiting hub busy indicators.
func unread(waiting []asked, why string) tea.Cmd {
	for _, each := range waiting {
		if hub := each.by.hub; hub != nil {
			hub.Quiet()
		}
	}
	return wm.Notify(why, wm.Error)
}

// learn preloads settings on startup so the command palette lists areas.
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

// take saves the service listing, rebuilds cached indexes, and updates palette areas.
func (s *settings) take(response *configv1.ListResponse) {
	s.groups, s.profile = response.GetGroups(), response.GetProfile()
	s.sections, s.all = ours(response.GetSections(), response.GetSettings())
	s.reindex()
	s.tell()
}

// tell publishes updated menu areas to the command palette.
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

// home returns grouped sidebar area rows (or ranked search results during a query), cached per settings revision.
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
	// Return empty rows while loading so no area is selected prematurely.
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
		core := coreArea(key)
		if !core {
			nonCore++
		}
		if s.showAll || core || s.changed(key) > 0 || key == s.pinned {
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

// homeCells returns display cells for full-width area rows: title, summary, and changed count.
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

// up returns the parent key under which section appears in the menu (GetInto target, parent section, or empty for root areas).
func (s *settings) up(section *configv1.Section) string {
	switch {
	case section.GetInto() != "":
		return section.GetInto()
	case section.GetArea():
		return ""
	}
	return section.GetParent()
}

// areaOf returns the root area containing section, or nil if unassigned.
func (s *settings) areaOf(section *configv1.Section) *configv1.Section {
	if section == nil {
		return nil
	}
	if area, listed := s.areaBy[section.GetKey()]; listed {
		return area
	}
	return s.climb(section)
}

// fail shows an error toast through the active hub or kit.
func (s *settings) fail(text string) tea.Cmd {
	if s.hub == nil {
		return wm.Notify(text, wm.Error)
	}
	return s.hub.Fail(text)
}

// done shows a completion toast through the active hub or kit.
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
