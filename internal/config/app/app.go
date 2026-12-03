package app

import (
	"cmp"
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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

const (
	// Screen of every setting, the settings menu: opened on a section by its key or searched for any other words
	Settings = "settings"
	// Screen that changes one setting, opened with its key, or one entry of a table setting with the entry's key
	Edit = "setting"
)

// Keymap context of the field one setting is typed into
const fieldContext = "settings.field"

var actions = []keys.Action{
	// The field types text, which uses ctrl+d
	{ID: "settings.default", Context: fieldContext, Label: "use default", Doc: "Put the setting back to its default", Default: []string{"ctrl+r"}},
}

// Group the row of the settings files is listed in among the areas
const filesGroup = string(config.GroupApp)

// Id of the row of the settings files among the areas, one no section key can be
const filesArea = ":files"

// Cells a value takes in a row before it is cut, the whole of it then shown under the list
const valueRoom = 48

// Entries of a group of values a row names before it counts the rest
const namedFields = 3

var (
	// The three columns of an option row: its name, the mark of a changed value, its value
	Columns = []render.Column{{}, {}, {Flex: 1}}
	// Columns of the areas filling the menu: a name, what is set there and how many settings inside were changed
	homeColumns = []render.Column{{}, {Flex: 8, Whole: true}, {Flex: 1, Right: true}}
	// Columns of what a search finds: those of the rows of a section, and at the right how many settings of a found area were changed
	foundColumns = []render.Column{{}, {}, {Flex: 1}, {Right: true}}
	// Column of the areas down the left of the menu: the name alone
	railColumns = []render.Column{{}}
)

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := configv1connect.NewConfigServiceClient(conn)
	// Settings of the menu on screen, nil while none is
	var live *settings
	// Settings of the menu on the profile: those of the menu on screen while it shows that profile, else new ones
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
				// The window switched to another profile: what was read of the one it left is read again for every view that shows it, and
				// the pages of the menu open on it are built again as they come into view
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

// Listings by app and profile: the menu and the option rows of every page on one profile share one, so a change kept by any of them is
// seen and drawn by all
var (
	listingsMu sync.Mutex
	listings   = map[listingKey]*listing{}
)

type listingKey struct {
	env     *cards.Env
	profile string
}

// The listing of the profile in the app of the kit, made the first time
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

// What the settings service listed for a profile, shared by every view that shows a part of it
type listing struct {
	groups   []*configv1.Group
	sections []*configv1.Section
	all      []*configv1.Setting
	// Sections by key
	byKey map[string]*configv1.Section
	// Key of the setting whose row covers each setting kept beside it as one choice, by the key of the one covered
	covered map[string]string
	// Areas a screen is the page of, by key
	screened map[string]bool
	// What is worked out of the settings each time they are read, which the rows are drawn from
	index
	// Areas as the kit was last told them
	told []tui.Area
	// Profile the settings were last read for, which every pane names
	profile string
	// Pages inside the areas whose pages are screens, by the key of the area, as each screen last answered, and the revision of them,
	// moving each time a screen answers with other pages than it did
	pages    map[string][]tui.Page
	pagesRev uint64
	// A search of the areas is under way
	searching bool
	// Reading of the pages now, the answers of an earlier one dropped; the areas whose screens it asks and those that have answered one;
	// how many screens have not answered it yet; whether it ran so long that the next reading no longer waits for it; whether another
	// reading was asked for while it ran; and whether the pages may read otherwise now than when they were last read
	pagesGen     int
	pagesWanted  map[string]bool
	pagesRead    map[string]bool
	pagesPending int
	pagesOverdue bool
	pagesAgain   bool
	pagesStale   bool
	// When the pages were first asked for: a search says it waits on a screen that never answered for a while after it, no longer
	pagesSince time.Time
	// Changes kept so far, so a reading that overlapped one is done again
	writes int
	// Tells the menu the pages inside its areas may read otherwise, run whenever the settings are read or a change is kept; nil while
	// there is no menu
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

// Someone waiting for the settings to be read: whose views say why when they could not be, what runs once they are, and whether that
// runs too when they could not be read, as it does for a page that only waits for the reading to be over
type asked struct {
	by     *settings
	then   func() tea.Cmd
	always bool
}

type settings struct {
	kit     *tui.Kit
	service configv1connect.ConfigServiceClient
	*listing
	// Profile the settings were opened on, the one in use when empty
	named string
	// Hub the views open over: a page of the menu, the hub of its areas, or the page of another screen that shows option rows
	hub *cards.Hub
	// The menu and the list of its areas with the rows it shows, nil for option rows on the page of another screen
	menu  *cards.Menu
	areas *cards.List
	rows  []row
	// Argument the page of each area is built with next, by the key of the area
	args map[string]string
	// Control of a setting that goes over the page of each area once its screen shows the page, by the key of the area
	controls map[string]pending
	// Form the value of a setting is typed into, where a refusal of that value is shown under its field
	typed *cards.Form
	// What the menu keeps of the rows of its areas between draws, shared with the pages it builds
	kept *menuRows
	// Whether the option rows of a page were asked for before: the first asking is the page opening, answered by what is known
	opened bool
}

// What a menu keeps of the rows of its areas between draws, each kept by what it was made from
type menuRows struct {
	// Rows of the areas and the columns they take down the left of the menu, for the revision of the settings they were listed at and
	// whether a reading of the settings had failed
	home struct {
		ok     bool
		rev    uint64
		failed bool
		rows   []row
		rail   int
	}
	// Everything a search of the areas may find before it is ranked: the rows with the lower case title and words of each and its kind, for
	// the revisions of the settings and of the pages they were gathered at, and the row of the settings files that ends what is found
	sought struct {
		ok            bool
		rev, pagesRev uint64
		rows          []row
		titles        []string
		abouts        []string
		kinds         []int
		files         row
	}
	// What a search found as last ranked, for the words searched
	ranked struct {
		ok    bool
		query string
		rows  []row
	}
	// What the list of the areas drew of its rows: filling the menu, down its left, and as a search lists what it found
	wide, rail, found drawn
}

// Control of a setting waiting for the page it goes over: the setting's key, and whether the person came straight to changing it, so the
// menu closes once it is changed
type pending struct {
	key    string
	direct bool
	// Views the hub of the area's page holds once the screen pushed the page: its own first view, the pages above it, then it
	depth int
}

// Something a row does besides opening a section or changing a setting
type action struct {
	title, about string
	// More words a search reads, and what tells the row apart from every other found, empty for a row of its own kind
	words, id string
	// Word on the button that does it
	verb string
	run  func() tea.Cmd
}

// Row of a list: a section to open, a setting to change, the advanced settings of a section, or something else the screen does
type row struct {
	section *configv1.Section
	setting *configv1.Setting
	// Section whose advanced settings the row opens
	advanced *configv1.Section
	act      *action
	// Titles of the sections the row is under, said before its name where rows of several sections are listed together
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

// Title of the menu, naming the profile when it is not the one a person starts with
func (s *settings) heading() string {
	if s.named != "" {
		return "Settings · " + s.named
	}
	return "Settings"
}

// The menu, made the first time: the areas under the headings of their groups, the page of the one in hand beside them, and everything
// there is to find once words are typed into the search over them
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
		Bar:     true,
		// The pages inside the areas are read when the menu opens, so a search lists them at once, and again as a search starts once the
		// settings were read or changed since, as a change may add or rename one
		Searched: func(l *cards.List, query string) tea.Cmd {
			s.searching = query != ""
			if query == "" {
				return nil
			}
			// The best hit, first in the order of what was found, is the row in hand as the words change
			l.Move(-len(s.rows))
			if s.pagesStale {
				return s.readPages()
			}
			return nil
		},
		Columns: homeColumns,
		// What a search finds is listed as the rows of a section are, the areas down the left by name alone
		Layout: func() []render.Column {
			switch {
			case list.Query() != "":
				return foundColumns
			case s.menu.Rail():
				return railColumns
			}
			return homeColumns
		},
		// The rows are kept as drawn and handed back as the very rows while none of them changed, so a frame that only moves a spinner beside
		// the areas, or the thousands of rows a search found, cost a lookup a row and no drawing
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
				return s.kept.found.detail(s, r, list.Cut(i, 2))
			case s.menu.Rail() || list.Shows(1):
				return nil
			default:
				return s.kept.wide.detail(s, r, false)
			}
		},
		Empty: func() string { return tui.Waiting(s.loaded, s.err, "No settings to show.") },
		// While a search waits on screens whose pages are not read yet, it says so quietly
		Status: func() string {
			if list.Query() != "" && s.pagesWaiting() {
				return "Looking for pages..."
			}
			return ""
		},
		Free: map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case list.Query() != "":
				return s.hints(s.rows, i)
			case i < 0:
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: s.areaActions(),
	})
	list.ToggleDetail()
	// What a search found is listed as the rows of a section are, an area as the list of areas reads it; the areas down the left by name
	// alone; and filling the menu with what is set in each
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
	// What a search finds is changed right there, over the rows found
	s.hub = s.menu.Home()
	// The areas known already are listed before the menu shows, so it can go to one of them first
	list.Refresh()
}

// What enter, reset and reload do on the areas: enter opens an area, or what a search found, a setting being changed right there
func (s *settings) areaActions() map[string]func(*cards.List, int) tea.Cmd {
	acts := s.rowActions(&s.rows)
	change := acts["hub.use"]
	acts["hub.use"] = func(l *cards.List, i int) tea.Cmd {
		r := s.rows[i]
		switch {
		case l.Query() == "":
			return s.menu.Go(s.idOf(r), true)
		case r.section != nil:
			return s.reach(r.section.GetKey())
		case r.act != nil:
			return r.act.run()
		}
		// A setting the page of a screen shows opens that page with its control over it
		if area := s.areaOf(s.section(r.setting.GetSection())); area != nil && s.mounted(area.GetKey()) {
			return s.toSetting(area.GetKey(), r.setting.GetKey(), false)
		}
		return change(l, i)
	}
	return acts
}

// Id of the area a row of the areas is, empty for any other row
func (s *settings) idOf(r row) string {
	switch {
	case r.section != nil:
		return r.section.GetKey()
	case r.act != nil:
		return filesArea
	}
	return ""
}

// Area on the row of the areas in hand, none while they are searched
func (s *settings) inHand() string {
	if s.areas.Query() != "" {
		return ""
	}
	if i := s.areas.Index(); i >= 0 && i < len(s.rows) {
		return s.idOf(s.rows[i])
	}
	return ""
}

// Columns the areas take down the left of the menu: their longest name or heading, with the mark of the row in hand before and a margin
// after
func (s *settings) rail() int {
	s.home(false)
	return s.kept.home.rail
}

// Columns the rows of the areas take down the left of the menu
func (s *settings) railOf(rows []row) int {
	n := 0
	for _, r := range rows {
		n = max(n, ansi.StringWidth(s.name(r)), ansi.StringWidth(strings.ToUpper(s.groupOf(r))))
	}
	return n + 4
}

// Page of an area: the screen made for it, opened with the argument it was asked with, else the list of its settings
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
			// Over the page the argument opens, at once when the screen shows it already, else once it pushed it and the pages above it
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

// Whether a screen is the page of the area
func (s *settings) mounted(id string) bool { return s.screened[id] }

// Shows the menu, made first when it was not
func (s *settings) show() tea.Cmd {
	s.build()
	if s.kit.WM.ShowsOverlay(s.menu) {
		return nil
	}
	return tea.Batch(s.kit.WM.ShowOverlay(s.menu), s.readPages())
}

// Opens the menu where the target is: a section on the page of its area, any other words searched. The sections known already, as they
// are from the start of the app, say where that is, so the menu goes there before it shows and the page of no other area is built or seen
// first; the settings are read again behind it and its rows follow them. A menu that knows no section yet says it reads them, and goes
// once they are read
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

// Opens the menu on the area, the keys on its page, the page built again with the argument when one is given. The menu goes to the area
// before it shows, so the page of no other area is built or seen first, and the settings are read again behind it: the page of a screen
// shows at once, the page of a section with the settings known and its rows as they are read again
func (s *settings) area(id, argument string) tea.Cmd {
	s.build()
	var drop tea.Cmd
	if _, rest := profile.Split(argument); rest != "" {
		s.args[id] = argument
		drop = s.menu.Drop(id)
	}
	there := tea.Batch(drop, s.menu.Go(id, true))
	screen := s.screen(id)
	return tea.Batch(there, s.show(), s.read(func() tea.Cmd {
		// A section that was not known before the settings were read had no page to build: it has one now
		if screen || s.menu.Page(id) != nil {
			return nil
		}
		return tea.Batch(s.menu.Drop(id), s.menu.Go(id, true))
	}))
}

// Whether a screen is the page of the area, known before the settings are read
func (s *settings) screen(id string) bool {
	for _, screen := range s.kit.Screens() {
		if id != "" && screen.Area == id {
			return true
		}
	}
	return false
}

// Opens the way to change one setting: the menu on the area of the setting with its control open over the page, the menu closing once
// the setting is changed when the person did nothing else there. A setting that the page changes with a view of its own opens that page
func (s *settings) one(key string) tea.Cmd {
	return s.ready(func() tea.Cmd {
		// A key answers to a setting in any case, and the key of a table may hold a name a person gave, kept as it was spelled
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
			return s.kit.WM.Toast("There is no setting named "+key+".", wm.Warn, wm.DefaultToastTTL)
		}
		if cover := s.find(s.covered[setting.GetKey()]); cover != nil {
			setting = cover
		}
		s.build()
		// A setting the page of a screen shows opens that page with its control over it. The menu goes to the area before it shows, so the
		// page of no other area is built or seen first, and to the page inside the area once the screen of the area said its pages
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

// Reads the pages inside the areas whose pages are screens, each screen's off the UI thread on its own so a slow one holds back no other.
// What was read before stays listed until a screen answers again; when it answers with other pages, they replace its old ones and, while a
// search lists them, the row in hand stays in hand. One reading runs at a time: asked for again while one runs, the pages are read once
// more when it ends, however often they were asked for meanwhile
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
	// A screen that has not answered once the wait is over is waited for no longer: the line that says a search waits goes, and a reading
	// asked for meanwhile starts. Its answer is still taken should it come before the next reading starts. A reading every screen answered
	// ends the wait at once
	cmds = append(cmds, tui.Async(func() func() tea.Cmd {
		select {
		case <-time.After(pagesWait):
		case <-answered:
			return nil
		case <-kit.Env.Ctx.Done():
		}
		return func() tea.Cmd {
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

// Takes the pages a screen answered for its area. Other pages than it answered before are found by a search from now on: one under way
// lists them at once, the row in hand staying in hand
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

// Keeps the pages a screen answered for its area, reporting whether they are other pages than it answered before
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

// The pages inside the areas may read otherwise now than when they were last read, as the settings were read again or a change was kept:
// a search under way in the menu on screen reads them again at once, and else the next search does as it starts, so nothing is read for a
// menu that is closed or lists only its areas
func (s *settings) stale() tea.Cmd {
	s.pagesStale = true
	if s.menu == nil || !s.searching || !s.kit.WM.ShowsOverlay(s.menu) {
		return nil
	}
	return s.readPages()
}

// How long a search says it waits on a screen that never answered
const pagesWait = 5 * time.Second

// Whether a search waits on a screen whose pages it lists that never answered, for a while after they were first asked for; a screen that
// answered once is listed as it last answered while it answers again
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

// Cells of a found area, as the list of areas reads it: its title, what is set there, and at the right how many settings inside were
// changed
func (s *settings) foundArea(r row) []string {
	t := s.kit.Env.Theme
	badge := ""
	if n := s.changed(r.section.GetKey()); n > 0 {
		badge = render.Cool(strconv.Itoa(n)+" changed", t)
	}
	return []string{r.section.GetTitle(), render.Dim(t.Glyphs.Forward, t), render.Dim(r.section.GetDescription(), t), badge}
}

// Rows a search finds in the order a person looks for them: the areas and sections, then the pages inside areas, then the settings; inside
// each kind a title that is the words typed first, then a title that holds them, then a description that holds them; the row of the
// settings files last. Everything there is to find is gathered once for the settings and the pages as last read, with the lower case title
// and words each row is ranked by, and ranked once for the words typed, so a search of thousands of settings ranks them again on a key
// without wording one of them again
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

// Rows of what a search finds for the pages inside the areas, after the areas and before the settings: each under the title of its area
// and the pages above it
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
			about := page.About
			if about == "" {
				about = "A page of " + section.GetTitle()
			}
			rows = append(rows, row{act: &action{title: page.Title, about: about, words: page.Words, id: "page:" + area + ":" + page.Argument,
				verb: "open", run: func() tea.Cmd { return s.openPage(area, page, "", false) }}, trail: trail})
		}
	}
	return rows
}

// Opens the area on the page, the keys on it, and the control of the setting at key over the page once the screen shows it; no control
// for no key. Direct says the person came straight to changing the setting, so the menu closes once it is changed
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

// Opens the setting where it is changed inside the area whose page is a screen: the page inside it that shows the setting, with its control
// over that page, else the area's own page with the control over it
func (s *settings) toSetting(area, key string, direct bool) tea.Cmd {
	best, most := tui.Page{}, -1
	for _, page := range s.pages[area] {
		if n := closeness(page, key); n > most {
			best, most = page, n
		}
	}
	return s.openPage(area, best, key, direct)
}

// How closely a page shows the setting at the key: the length of the key of the page that covers it, the longest when the page names the
// setting itself, so the page of a service wins over the page of the part it is in; -1 for a page that does not show it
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

// Opens what the menu was opened on: a section on the page of its area, the sections between them opened, and any other words searched
func (s *settings) reach(target string) tea.Cmd {
	if target == "" {
		return nil
	}
	section := s.section(target)
	area := s.areaOf(section)
	if area == nil {
		return s.menu.Search(target)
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

// Sections from the one under the area down to the section, as a person opens them one by one; those whose settings go into another
// section are none of them
func (s *settings) chain(section, area *configv1.Section) []*configv1.Section {
	var chain []*configv1.Section
	for at := section; at != nil && at.GetKey() != area.GetKey(); at = s.section(s.up(at)) {
		if at.GetInto() == "" {
			chain = append([]*configv1.Section{at}, chain...)
		}
	}
	return chain
}

// Runs then once the settings are read: at once when they were, else after reading them
func (s *settings) ready(then func() tea.Cmd) tea.Cmd {
	if s.loaded && s.err == nil {
		return then()
	}
	return s.read(then)
}

// Reads every setting again, refreshes the lists that show them and tells the kit the areas, then runs then. One reading runs at a time
// for a profile, whoever asks: asked for while one runs, the settings are read once more when it ends, for everyone who asked meanwhile,
// so each is answered by a reading that began after they asked and a row of pages that all ask at once costs two readings, not one each
func (s *settings) read(then func() tea.Cmd) tea.Cmd { return s.await(asked{by: s, then: then}) }

// Has the settings read for someone who waits for them, by the reading under way when one is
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

// Reads every setting for those who wait for it, then for those who asked while it read
func (s *settings) fetch() tea.Cmd {
	l := s.listing
	writes := l.writes
	return tui.Async(func() func() tea.Cmd {
		response, err := s.service.List(s.kit.Env.Ctx, &configv1.ListRequest{Profile: s.named, Entries: true})
		return func() tea.Cmd {
			// A change kept while the settings were read may be missing from what was read, so they are read again, which answers those
			// who asked meanwhile too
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
			// Why the settings could not be read is said last, so nothing a page does once the reading is over takes the note away
			if err != nil {
				cmds = append(cmds, unread(waiting, tui.Reason(err)))
			}
			if queued := l.queued; len(queued) > 0 && !l.reading {
				l.queued, l.waiting, l.reading = nil, queued, true
				cmds = append(cmds, queued[0].by.fetch())
			}
			return tea.Batch(cmds...)
		}
	})
}

// Says why the settings could not be read to everyone who waited for them: once under each of their hubs, which takes the place of a
// note saying the reading is under way whether the hub is on screen or not, and once in a toast for all whose hub is not on screen
func unread(waiting []asked, why string) tea.Cmd {
	var cmds []tea.Cmd
	said := map[*cards.Hub]bool{}
	toasted := false
	for _, each := range waiting {
		hub := each.by.hub
		if hub != nil && !said[hub] {
			said[hub] = true
			cmds = append(cmds, hub.Fail(why))
		}
		if (hub == nil || !hub.Shown()) && !toasted {
			toasted = true
			cmds = append(cmds, each.by.kit.WM.Toast(why, wm.Error, wm.DefaultToastTTL))
		}
	}
	return tea.Batch(cmds...)
}

// Reads the settings once as the app starts, so the palette lists the areas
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

// Keeps what the service listed, works out of it what the rows are drawn from, and tells the kit the areas
func (s *settings) take(response *configv1.ListResponse) {
	s.groups, s.sections, s.all, s.profile = response.GetGroups(), response.GetSections(), response.GetSettings(), response.GetProfile()
	s.reindex()
	s.tell()
}

// Tells the kit the areas of the menu when they are other areas than it was last told, which the palette lists
func (s *settings) tell() {
	var areas []tui.Area
	for _, r := range s.home(false) {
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

// Rows of the areas: those with something to change or a page made for them, in their groups, the settings files among those of the app.
// Everything there is to find once words are typed. The areas are listed once for the settings as last read
func (s *settings) home(searching bool) []row {
	if searching {
		query := ""
		if s.areas != nil {
			query = s.areas.Query()
		}
		return s.search(query)
	}
	k := &s.kept.home
	if failed := s.err != nil; !k.ok || k.rev != s.rev || k.failed != failed {
		k.ok, k.rev, k.failed = true, s.rev, failed
		k.rows = s.listed()
		k.rail = s.railOf(k.rows)
	}
	return k.rows
}

// The areas as the settings last read list them
func (s *settings) listed() []row {
	// Before any section is known the menu lists nothing and says it reads them, so no row is in hand whose page would show meanwhile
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

// Row of the settings files, which opens their page
func (s *settings) filesAction() *action {
	return &action{title: "Settings files", about: "Open the settings files and your keys file in an editor", verb: "open",
		run: func() tea.Cmd { return s.menu.Go(filesArea, true) }}
}

// Heading of the group a row of the areas is listed under
func (s *settings) groupOf(r row) string {
	id := filesGroup
	if r.section != nil {
		id = r.section.GetGroup()
	}
	for _, group := range s.groups {
		if group.GetId() == id {
			return group.GetTitle()
		}
	}
	return ""
}

// Cells of a row of the areas filling the menu: its name, what is set there and how many settings inside were changed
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

// Section a section is listed under in the menu: the area its settings go into, none for an area, else the section its key sits under
func (s *settings) up(section *configv1.Section) string {
	switch {
	case section.GetInto() != "":
		return section.GetInto()
	case section.GetArea():
		return ""
	}
	return section.GetParent()
}

// Area of the menu a section belongs to, nil for none
func (s *settings) areaOf(section *configv1.Section) *configv1.Section {
	if section == nil {
		return nil
	}
	if area, listed := s.areaBy[section.GetKey()]; listed {
		return area
	}
	return s.climb(section)
}

// Says why something failed under the hub, and in a toast as well while the hub is not on screen: the note under a hub out of view still
// takes the place of a note that says work is under way, so that never turns on once the work has failed
func (s *settings) fail(text string) tea.Cmd {
	if s.hub == nil {
		return s.kit.WM.Toast(text, wm.Error, wm.DefaultToastTTL)
	}
	said := s.hub.Fail(text)
	if s.hub.Shown() {
		return said
	}
	return tea.Batch(said, s.kit.WM.Toast(text, wm.Error, wm.DefaultToastTTL))
}

func decode(value string) any {
	var decoded any
	if yaml.Unmarshal([]byte(value), &decoded) != nil {
		return nil
	}
	return decoded
}
