package app

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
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

// Screen identifies the tools screen
const Screen = "tools"

// Page headings, in page order: ready groups, groups that need setup, then places and toolsets (headings in places.go), then options
const (
	readyHeading   = "Ready"
	setupHeading   = "Needs setup"
	optionsHeading = "Options"
)

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := toolsv1connect.NewToolServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupAbilities,
		Order: 10,
		Title: "Tools",
		Short: "Turn the agent's tools on or off",
		Slash: []string{"tools"},
		Usage: "[@profile] [enable|disable <tool or group>...|search <words>|place <place>|<group>]",
		Area:  toolsconfig.Key,
		Pages: func(kit *tui.Kit, name string) []tui.Page { return toolPages(kit, service, name) },
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			words := strings.Fields(rest)
			if len(words) > 1 && (words[0] == "enable" || words[0] == "disable") {
				return turn(kit, service, name, words[0] == "enable", words[1:])
			}
			c := &catalog{kit: kit, service: service, settings: settings, profile: name}
			// The search word opens the tools page and shows the agent tool search results for the remaining words over it
			if len(words) > 1 && words[0] == "search" {
				return tea.Batch(c.open(""), c.search(strings.Join(words[1:], " ")))
			}
			// The place word opens the page for one place, where the user switches the toolsets for its sessions on and off
			if len(words) == 2 && words[0] == "place" {
				return c.open(PlaceOf + words[1])
			}
			return c.open(strings.TrimSpace(rest))
		},
	}}
}

// turn switches tools on or off with the same server call that the page switches use, and shows the server reply in a toast. /tools enable
// and /tools disable call it
func turn(kit *tui.Kit, service toolsv1connect.ToolServiceClient, name string, on bool, words []string) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		response, err := service.Turn(kit.Env.Ctx, &toolsv1.TurnRequest{Profile: name, Words: words, On: on})
		return func() tea.Cmd {
			switch {
			case err != nil:
				return kit.WM.Toast("The tools were not changed. "+lang.Reason(err), wm.Error, wm.DefaultToastTTL)
			case len(response.GetTurned()) == 0:
				// The server switched nothing: the words did not match a known tool, or each matched tool has its switch on another page
				return kit.WM.Toast(response.GetSaid(), wm.Warn, wm.DefaultToastTTL)
			}
			return kit.WM.Toast(response.GetSaid(), wm.Success, wm.DefaultToastTTL)
		}
	})
}

// catalog is the tools page for one profile. It lists tool groups with their states, places, toolsets, a search through every tool and the
// area options, and opens a page for each group
type catalog struct {
	kit      *tui.Kit
	service  toolsv1connect.ToolServiceClient
	settings configv1connect.ConfigServiceClient
	profile  string
	hub      *cards.Hub
	list     *cards.List
	options  *configapp.Rows
	groups   []*toolsv1.Group
	tools    []*toolsv1.Tool
	// searching reports the tool search state for a new session on the profile
	searching *toolsv1.Searching
	// sets has every toolset on the profile and places has every place with the toolsets it gets, from the last read
	sets   []*toolsv1.Set
	places []*toolsv1.Place
	// byTitle maps each title to its group, byGroup maps a group title to the group tools, titles maps a group title to the tool titles,
	// and said maps each tool to the lowercase text that search matches. index builds them on every read so rows and their panes find
	// things without a scan
	byTitle map[string]*toolsv1.Group
	byGroup map[string][]*toolsv1.Tool
	titles  map[string][]string
	said    map[*toolsv1.Tool]string
	loaded  bool
	err     error
	rows    []row
	// shown has the cells last given to the list. same returns this slice again while the rows and their cells stay equal
	shown [][]string
	// views tracks the lists on group pages opened over this page. They refresh each time this page reads the tools
	views cards.Watched
}

// row is one page row: a group, a place, a toolset, a tool that a search found, the tool search row, an option or the advanced options row
type row struct {
	group    *toolsv1.Group
	tool     *toolsv1.Tool
	place    *toolsv1.Place
	set      *toolsv1.Set
	setting  *configv1.Setting
	search   bool
	advanced bool
}

func (c *catalog) open(argument string) tea.Cmd {
	t := c.kit.Env.Theme
	c.list = cards.NewList(c.kit.Env, cards.ListSpec{
		Title:   "Tools",
		Glyph:   t.Glyphs.Tools,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			searching := c.list.Query() != ""
			rows := c.order(searching)
			cells := make([][]string, len(rows))
			for i, r := range rows {
				cells[i] = c.cells(r, searching)
			}
			c.shown = same(rows, c.rows, cells, c.shown)
			c.rows = rows
			return c.shown
		},
		Group:  func(i int) string { return c.heading(c.rows[i]) },
		Words:  func(i int) string { return c.words(c.rows[i]) },
		Detail: func(i int) []string { return c.detail(c.rows[i]) },
		Facts: func(i int) []render.Fact {
			switch r := c.rows[i]; {
			case r.place != nil:
				return placeFacts(r.place)
			case r.set != nil:
				return setFacts(r.set)
			}
			return c.options.Facts(c.rows[i].setting)
		},
		Empty: func() string { return tui.Waiting(c.loaded, c.err, "No tools yet.") },
		Free:  map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint { return c.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd { return c.use(c.rows[i]) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := c.rows[i].setting; setting != nil {
					return c.options.Reset(l, setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return tea.Batch(c.read(true, nil), c.options.Load(nil)) },
		},
	})
	c.list.ToggleDetail()
	hub, cmd := c.kit.Show(Screen, c.list)
	c.hub = hub
	c.options = configapp.NewRows(c.kit, hub, c.settings, c.profile)
	c.options.Watch(c.list)
	return tea.Batch(cmd, c.options.Load(nil), c.read(false, func() tea.Cmd {
		if argument == "" {
			return nil
		}
		// A tool argument opens the page for its group with that tool selected
		if name, ok := strings.CutPrefix(argument, ToolOf); ok {
			for _, tool := range c.tools {
				if group := c.group(tool.GetGroup()); tool.GetName() == name && group != nil {
					return c.enter(group, name)
				}
			}
			return c.hub.Fail("There is no tool " + name + ".")
		}
		// A place argument opens the page for that place, where the user switches its toolsets on and off
		if name, ok := strings.CutPrefix(argument, PlaceOf); ok {
			if c.spot(name) == nil {
				return c.hub.Fail("There is no place " + name + ".")
			}
			return c.placePage(name)
		}
		for _, group := range c.groups {
			if strings.EqualFold(group.GetTitle(), argument) {
				return c.enter(group, "")
			}
		}
		return c.hub.Fail("There is no tool group " + argument + ".")
	}))
}

func (c *catalog) load() tea.Cmd { return c.read(false, nil) }

// read reads the tools and their groups again, then runs then. A read the user asked for shows a busy note in the foot. A failed read
// raises a toast with the reason when the failure is new or the user asked for the read.
func (c *catalog) read(busy bool, then func() tea.Cmd) tea.Cmd {
	note := 0
	if busy {
		note = c.hub.Busy("Reading the tools...")
	}
	return tui.Async(func() func() tea.Cmd {
		response, err := c.service.List(c.kit.Env.Ctx, &toolsv1.ListRequest{Profile: c.profile})
		return func() tea.Cmd {
			if busy {
				c.hub.Over(note)
			}
			var failed tea.Cmd
			if err != nil && (busy || c.err == nil || lang.Reason(err) != lang.Reason(c.err)) {
				failed = c.hub.Fail(lang.Reason(err))
			}
			c.err, c.loaded = err, true
			if err == nil {
				c.groups, c.tools, c.searching = response.GetGroups(), response.GetTools(), response.GetSearching()
				c.sets, c.places = response.GetSets(), response.GetPlaces()
				c.index()
			}
			c.list.Refresh()
			c.views.Refresh()
			if then != nil {
				return tea.Batch(failed, then())
			}
			return failed
		}
	})
}

// index rebuilds the title, group and search text lookups from the tools last read
func (c *catalog) index() {
	c.byTitle = make(map[string]*toolsv1.Group, len(c.groups))
	for _, group := range c.groups {
		// The first group with a title wins when titles repeat
		if _, taken := c.byTitle[group.GetTitle()]; !taken {
			c.byTitle[group.GetTitle()] = group
		}
	}
	c.byGroup, c.titles = map[string][]*toolsv1.Tool{}, map[string][]string{}
	c.said = make(map[*toolsv1.Tool]string, len(c.tools))
	for _, tool := range c.tools {
		c.byGroup[tool.GetGroup()] = append(c.byGroup[tool.GetGroup()], tool)
		c.titles[tool.GetGroup()] = append(c.titles[tool.GetGroup()], tool.GetTitle())
		c.said[tool] = strings.ToLower(tool.GetAbout() + " " + tool.GetName() + " " + tool.GetToolset())
	}
}

// order returns the page rows: ready groups, groups that need setup, places, toolsets, the tool search row, the options and the advanced
// options row. During a search it returns every tool that the user can switch here, and each row shows its switch
func (c *catalog) order(searching bool) []row {
	if !c.loaded || c.err != nil {
		return nil
	}
	var rows []row
	if searching {
		for _, tool := range c.tools {
			if group := c.group(tool.GetGroup()); group != nil && !group.GetElsewhere() {
				rows = append(rows, row{tool: tool})
			}
		}
		return rows
	}
	var readyGroups, setupGroups []*toolsv1.Group
	for _, group := range c.groups {
		if group.GetNote() != "" {
			setupGroups = append(setupGroups, group)
		} else {
			readyGroups = append(readyGroups, group)
		}
	}
	for _, group := range readyGroups {
		rows = append(rows, row{group: group})
	}
	for _, group := range setupGroups {
		rows = append(rows, row{group: group})
	}
	for _, place := range c.places {
		rows = append(rows, row{place: place})
	}
	for _, set := range c.composites() {
		rows = append(rows, row{set: set})
	}
	rows = append(rows, row{search: true})
	everyday, _ := c.options.Section(toolsconfig.Key)
	for _, setting := range everyday {
		rows = append(rows, row{setting: setting})
	}
	if _, _, ok := c.options.Advanced(toolsconfig.Key); ok {
		rows = append(rows, row{advanced: true})
	}
	return rows
}

// group returns the group with the title from the last read, or nil when no group has that title
func (c *catalog) group(title string) *toolsv1.Group { return c.byTitle[title] }

// toolsOf returns the tools in the group with the given title
func (c *catalog) toolsOf(title string) []*toolsv1.Tool { return c.byGroup[title] }

// same returns the earlier cells when the rows and their cells are unchanged, and the new cells otherwise. Returning the same slice tells a
// list that nothing on screen changed, so it skips filtering, measuring and asking for row panes again
func same[R comparable](rows, before []R, cells, was [][]string) [][]string {
	if was != nil && slices.Equal(rows, before) && slices.EqualFunc(cells, was, func(a, b []string) bool { return slices.Equal(a, b) }) {
		return was
	}
	return cells
}

func (c *catalog) heading(r row) string {
	switch {
	case r.group != nil:
		if r.group.GetNote() != "" {
			return setupHeading
		}
		return readyHeading
	case r.place != nil:
		return placesHeading
	case r.set != nil:
		return setsHeading
	case r.tool != nil:
		return ""
	}
	return optionsHeading
}

// cells returns the cells for a row: a group with its state, a place, a toolset, a found tool with its group before it and its switch, an
// option, the tool search row or the advanced row
func (c *catalog) cells(r row, searching bool) []string {
	t := c.kit.Env.Theme
	switch {
	case r.group != nil:
		return []string{r.group.GetTitle(), "", c.state(r.group)}
	case r.place != nil:
		return c.placeCells(r.place)
	case r.set != nil:
		return c.setCells(r.set)
	case r.tool != nil:
		sep := " " + t.Glyphs.Forward + " "
		return []string{render.Dim(r.tool.GetGroup()+sep, t) + r.tool.GetTitle(), "", toolState(r.tool, t)}
	case r.setting != nil:
		return c.options.Cells(r.setting)
	case r.search:
		return c.searchCells()
	}
	cells, _, _ := c.options.Advanced(toolsconfig.Key)
	return cells
}

// state returns the group state text from the server, such as On, Off or 3 of 4 on, with the note on how many enabled tools cannot run. A
// group with its switches on another page shows its tool count instead
func (c *catalog) state(group *toolsv1.Group) string {
	t := c.kit.Env.Theme
	if group.GetElsewhere() {
		return strs.Count(int(group.GetTotal()), "tool")
	}
	said := group.GetState()
	if note := group.GetNote(); note != "" {
		said += render.Dim(" · "+note, t)
	}
	return said
}

// toolState returns the switch text for a tool: On or Off, with a dim note when an enabled tool lacks something it needs to run
func toolState(tool *toolsv1.Tool, t theme.Theme) string {
	switch {
	case tool.GetDisabled():
		return "Off"
	case tool.GetLacks() != "":
		return "On" + render.Dim(" · can't run", t)
	}
	return "On"
}

// words returns the text that a search matches for a row besides its cells: a tool description, name and toolset, the tool titles in a
// group, and the details for a place, a toolset or the search row
func (c *catalog) words(r row) string {
	switch {
	case r.tool != nil:
		if said, ok := c.said[r.tool]; ok {
			return said
		}
		return r.tool.GetAbout() + " " + r.tool.GetName() + " " + r.tool.GetToolset()
	case r.group != nil:
		return strings.Join(c.titles[r.group.GetTitle()], " ")
	case r.place != nil:
		return r.place.GetName() + " " + r.place.GetAbout() + " place " + r.place.GetBase()
	case r.set != nil:
		return r.set.GetTitle() + " " + r.set.GetAbout() + " toolset composite " + strings.Join(r.set.GetMembers(), " ")
	case r.search:
		return "deferred found search listing"
	}
	return ""
}

// detail returns the lines under the list for the selected row, kept short with clean gaps between sections.
func (c *catalog) detail(r row) []string {
	t := c.kit.Env.Theme
	switch {
	case r.group != nil:
		if blocked := blockedSummary(r.group, t); len(blocked) > 0 {
			return blocked
		}
		if r.group.GetElsewhere() {
			return []string{"Managed by its server."}
		}
		return nil
	case r.place != nil:
		return c.placeDetail(r.place)
	case r.set != nil:
		return c.setDetail(r.set)
	case r.tool != nil:
		return c.toolDetail(r.tool)
	case r.setting != nil:
		return c.options.Detail(r.setting)
	case r.search:
		return c.searchDetail()
	}
	return nil
}

// toolDetail formats a tool's description, unavailability reason, and active places cleanly.
func (c *catalog) toolDetail(tool *toolsv1.Tool) []string {
	t := c.kit.Env.Theme
	var about, lacks, reached []string
	if text := strs.Full(tool.GetAbout()); text != "" {
		about = []string{text}
	}
	if reason := tool.GetLacks(); reason != "" && !tool.GetDisabled() {
		lacks = []string{render.Warm("Unavailable: "+reason, t)}
	}
	if line := c.reached(tool); line != "" {
		reached = []string{render.Dim(line, t)}
	}
	return render.Blocks(about, lacks, reached)
}

// setFacts summarizes a composite toolset's members without dumping a huge slug list.
func setFacts(set *toolsv1.Set) []render.Fact {
	members := set.GetMembers()
	if len(members) == 0 {
		return nil
	}
	const limit = 5
	shown := members
	suffix := ""
	if len(members) > limit {
		shown = members[:limit]
		suffix = fmt.Sprintf(", +%d more", len(members)-limit)
	}
	return []render.Fact{{Label: "Includes", Value: strings.Join(shown, ", ") + suffix}}
}

// blockedSummary groups blocked tools in a group by shared reason without listing walls of tool names.
func blockedSummary(group *toolsv1.Group, t theme.Theme) []string {
	items := group.GetBlocked()
	if len(items) == 0 {
		return nil
	}
	var order []string
	toolsByWhy := map[string][]string{}
	for _, item := range items {
		why := item.GetWhy()
		if _, seen := toolsByWhy[why]; !seen {
			order = append(order, why)
		}
		toolsByWhy[why] = append(toolsByWhy[why], item.GetTool())
	}
	if len(order) == 1 && len(items) >= int(group.GetTotal()) {
		return []string{render.Warm(order[0], t)}
	}
	blocks := make([][]string, 0, len(order))
	for _, why := range order {
		tools := toolsByWhy[why]
		var line string
		switch {
		case len(tools) == 1:
			line = tools[0] + ": " + why
		case len(tools) <= 3:
			line = why + " (" + strings.Join(tools, ", ") + ")"
		default:
			line = fmt.Sprintf("%s (%s, +%d more)", why, strings.Join(tools[:3], ", "), len(tools)-3)
		}
		blocks = append(blocks, []string{render.Warm(line, t)})
	}
	return render.Blocks(blocks...)
}

// hints returns the buttons for the selected row
func (c *catalog) hints(i int) []wm.Hint {
	if i < 0 || i >= len(c.rows) {
		return nil
	}
	switch r := c.rows[i]; {
	case r.group != nil, r.place != nil:
		return []wm.Hint{{Action: "hub.use", Label: "open"}}
	case r.set != nil && r.set.GetOwn():
		return []wm.Hint{{Action: "hub.use", Label: "change"}}
	case r.set != nil:
		return []wm.Hint{{Action: "hub.use", Label: "customize"}}
	case r.tool != nil:
		if r.tool.GetDisabled() {
			return []wm.Hint{{Action: "hub.use", Label: "enable"}}
		}
		return []wm.Hint{{Action: "hub.use", Label: "disable"}}
	case r.setting != nil:
		return c.options.Hints(r.setting)
	case r.search:
		return []wm.Hint{{Action: "hub.use", Label: "settings"}}
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}}
}

// use runs Enter on a row. It opens a group, or the settings area for a group with its switches there. It opens a place page or the
// toolset settings, flips a tool, changes an option, opens the tool search settings or opens the advanced options
func (c *catalog) use(r row) tea.Cmd {
	switch {
	case r.group != nil && r.group.GetElsewhere():
		return c.area(r.group)
	case r.group != nil:
		return c.enter(r.group, "")
	case r.place != nil:
		return c.placePage(r.place.GetName())
	case r.set != nil:
		return c.ownSets()
	case r.tool != nil:
		return c.flip(r.tool)
	case r.setting != nil:
		return c.options.Change(r.setting)
	case r.search:
		return c.searchSettings()
	}
	_, open, _ := c.options.Advanced(toolsconfig.Key)
	return open()
}

// flip switches a tool on or off with the same server call that /tools enable and /tools disable use, and shows the server reply
func (c *catalog) flip(tool *toolsv1.Tool) tea.Cmd {
	to := "off"
	if tool.GetDisabled() {
		to = "on"
	}
	c.hub.Busy("Turning " + cmp.Or(tool.GetTitle(), tool.GetName()) + " " + to + "...")
	return tui.Call(c.hub, func() (*toolsv1.TurnResponse, error) {
		return c.service.Turn(c.kit.Env.Ctx, &toolsv1.TurnRequest{Profile: c.profile, Words: []string{tool.GetName()}, On: tool.GetDisabled()})
	}, func(r *toolsv1.TurnResponse) tea.Cmd {
		return tea.Batch(c.hub.Done(r.GetSaid()), c.load(), c.options.Load(nil))
	})
}

// area opens the area with the group options: the page for that area when a screen has it, otherwise its settings section
func (c *catalog) area(group *toolsv1.Group) tea.Cmd {
	for _, screen := range c.kit.Screens() {
		if screen.Area == group.GetArea() {
			return c.kit.Open(screen.ID, profile.Join(c.profile, group.GetOpens()))
		}
	}
	return c.kit.Open(configapp.Settings, profile.Join(c.profile, group.GetArea()))
}

// inside returns the setting count for a section row and how many of them the settings file sets
func (c *catalog) inside(key string) string {
	everyday, advanced := c.options.Section(key)
	changed := 0
	for _, setting := range append(everyday, advanced...) {
		if setting.GetSource() == configv1.Source_SOURCE_FILE {
			changed++
		}
	}
	said := strs.Count(len(everyday)+len(advanced), "setting")
	if changed > 0 {
		said += ", " + strconv.Itoa(changed) + " changed"
	}
	return said
}

// ToolOf starts a tools screen argument that opens the group page for one tool with that tool selected, such as tool:web_search
const ToolOf = "tool:"

// toolPages returns the pages inside Tools that a Settings search finds: the page for each group, each tool as its group page with that
// tool selected, and the page for each place. A group with its switches in another area appears under that area
func toolPages(kit *tui.Kit, service toolsv1connect.ToolServiceClient, name string) []tui.Page {
	response, err := service.List(kit.Env.Ctx, &toolsv1.ListRequest{Profile: name})
	if err != nil {
		return nil
	}
	here := map[string]bool{}
	var pages []tui.Page
	for _, group := range response.GetGroups() {
		if group.GetElsewhere() {
			continue
		}
		here[group.GetTitle()] = true
		var keys, words []string
		for _, section := range group.GetSections() {
			keys = append(keys, section+".")
		}
		for _, tool := range response.GetTools() {
			if tool.GetGroup() == group.GetTitle() {
				words = append(words, tool.GetName(), tool.GetTitle())
			}
		}
		pages = append(pages, tui.Page{Title: group.GetTitle(), About: group.GetNote(), Words: strings.Join(words, " "), Argument: group.GetTitle(),
			Keys: keys})
	}
	for _, tool := range response.GetTools() {
		if here[tool.GetGroup()] {
			pages = append(pages, tui.Page{Title: cmp.Or(tool.GetTitle(), tool.GetName()), Trail: []string{tool.GetGroup()}, About: tool.GetAbout(),
				Words: tool.GetName() + " " + tool.GetDescription(), Argument: ToolOf + tool.GetName()})
		}
	}
	// Each place has a page, where the user switches the toolsets for its sessions on and off
	for _, place := range response.GetPlaces() {
		pages = append(pages, tui.Page{Title: place.GetTitle() + " tools", Trail: []string{placesHeading}, About: place.GetAbout(),
			Words: place.GetName() + " toolsets place " + place.GetBase(), Argument: PlaceOf + place.GetName(), Keys: []string{toolsconfig.Places + "."}})
	}
	return pages
}
