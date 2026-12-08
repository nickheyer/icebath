// The page of Skills: the categories of skills with how many of each are on, the page of each category with a switch per skill, a search of
// every skill, the page of each skill, finding and installing skills, bundles, sources, trusted projects, the skills you changed, and the
// options of the area
package app

import (
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	hubconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/skills/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1/packagesv1connect"
	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the skills
const Screen = "skills"

// Keymap context of the rows of skills
const context = "skills"

// App whose own turned off skills this app turns on and off
const surface = "tui"

// Headings of the page: the categories, then the options
const (
	categoriesGroup = "Categories"
	optionsGroup    = "Options"
)

// Sections under Skills whose settings are a page each, in the order they are listed
var sections = []string{skillsconfig.Variables, skillsconfig.Values, hubconfig.Hub}

// What the argument of the screen opens over the page, besides the words of /skills
const (
	categoryOf = "category:"
	skillOf    = "skill:"
	bundleOf   = "bundle:"
	sectionOf  = "section:"
	changedArg = "changed"
)

type screens struct{}

func Register(registry *app.Registry, views *toolsapp.Registry) {
	registry.Register(screens{})
	views.Register(results{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := skillsv1connect.NewSkillsServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	programs := packagesv1connect.NewPackageServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupAbilities,
		Order: 20,
		Title: "Skills",
		Short: "Turn skills on or off and install new ones",
		Slash: []string{"skills"},
		Usage: "[@profile] [list|hub|bundles|sources|trusted|changed|pending|browse [page]|search <words>|inspect <name>|install <name or address>|" +
			"<words to find>]",
		Area:  skillsconfig.Key,
		Where: map[string]string{context: "skills page"},
		Actions: []keys.Action{
			{ID: "skills.turn", Context: context, Label: "toggle", Doc: "Turn the selected skill on or off", Default: []string{"t"}},
			// The list of the skill hub types into its filter, which uses ctrl+f
			{ID: "skills.search", Context: context, Label: "search", Doc: "Search the skill hub registries", Default: []string{"ctrl+o"}},
		},
		Pages: func(kit *tui.Kit, name string) []tui.Page { return skillPages(kit, service, name) },
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			s := &screen{kit: kit, service: service, settings: settings, packages: programs, profile: name, dir: workDir(kit), waiting: map[string]bool{},
				markdown: render.NewMarkdown()}
			return s.open(rest)
		},
	}}
}

type screen struct {
	kit      *tui.Kit
	service  skillsv1connect.SkillsServiceClient
	settings configv1connect.ConfigServiceClient
	// Installs the Python sets the scripts of skills need
	packages packagesv1connect.PackageServiceClient
	// Profile the page was opened on, the one in use when empty, and the folder of the session it was opened from, read once so the calls
	// it makes off the UI loop all ask about the one folder
	profile string
	dir     string
	hub     *cards.Hub
	root    *cards.List
	options *configapp.Rows
	// Search, registry and page the skill hub shows
	query  string
	source string
	page   int
	// Installs staged by this page that wait for the user's yes, by the id of the staged copy
	waiting map[string]bool
	// Renderer of the SKILL.md of the skills the page reads
	markdown *render.Markdown
	// Skills as last read, with the bundles and the folder they are kept in, and the sources the rows that open them count
	state     *skillsv1.ListResponse
	bundled   []*skillsv1.Bundle
	bundleDir string
	taps      []*skillsv1.SkillTap
	loaded    bool
	err       error
	rows      []row
	// Generation of what was last read, moving each time a reading is shown, which the rows of every view are kept by
	gen int
	// What the views look up in the skills as last read, made once as they are read: each skill by its name, each category by its name, the
	// skills of each category in the order of their names and those names in words, every skill in the order of the categories, the
	// skills installed from the hub and those you changed or made
	byName     map[string]*skillsv1.Skill
	categories map[string]*skillsv1.Category
	byCategory map[string][]*skillsv1.Skill
	named      map[string]string
	ordered    []*skillsv1.Skill
	fromHub    []*skillsv1.Skill
	mine       []*skillsv1.Skill
	// Rows of the page and their cells as last made: every skill while searched, otherwise the categories, what the page opens and the
	// options
	searched, listed cached
	// Lists of the pages opened over the page, read again with it
	views cards.Watched
	// Puts what was just made in hand once the skills are read again, nil for nothing
	after func()
	// Readings of the skills asked for, of which only the last is shown, the last shown, and what to run once it is, asked of it and of
	// those before it
	reading int
	landed  int
	thens   []func() tea.Cmd
	// Updates of skills from the hub that ran on this page, which the page of updates checks them again after
	updated int
}

// Row of the page: a category, a skill a search found, something the page opens or does, an option, a section of options or the row of the
// advanced options. A skill's row holds the words a search reads of it and its description as a sentence, made once with the row
type row struct {
	category     *skillsv1.Category
	skill        *skillsv1.Skill
	words, about string
	act          *act
	setting      *configv1.Setting
	section      string
	advanced     bool
}

// Rows of a view and their cells as last made, for the generation of what was read and the theme they were made for
type cached struct {
	ok    bool
	gen   int
	look  theme.ID
	rows  []row
	cells [][]string
}

// Something a row does: its name, what it holds or says, what it does, the word on its button, whether it opens a page, and the work. On a
// page that lists what it does under headings, the heading of its row
type act struct {
	title, value, about, verb string
	opens                     bool
	run                       func(l *cards.List) tea.Cmd
	group                     string
}

// Scope of every call: the profile of the page and the folder of the session it was opened from
func (s *screen) scope() *skillsv1.Scope {
	return &skillsv1.Scope{Profile: s.profile, Directory: s.dir}
}

// Folder of the session in view, none when the app has no session
func workDir(kit *tui.Kit) string {
	if kit.Env.WorkDir == nil {
		return ""
	}
	return kit.Env.WorkDir()
}

// Shows the page, then reads the skills and the options, then opens what the argument names over the page
func (s *screen) open(argument string) tea.Cmd {
	t := s.kit.Env.Theme
	s.root = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Skills",
		Glyph:   t.Glyphs.Ext,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Status:  s.status,
		Columns: configapp.Columns,
		Rows:    func() [][]string { return s.pageCells(s.root.Query() != "") },
		Group:   func(i int) string { return s.group(s.rows[i]) },
		Words:   func(i int) string { return s.rows[i].words },
		Detail: func(i int) []string {
			if i < 0 || i >= len(s.rows) {
				return nil
			}
			return s.detail(s.rows[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(s.rows) {
				return nil
			}
			return s.options.Facts(s.rows[i].setting)
		},
		Empty: func() string {
			if q := s.root.Query(); q != "" {
				return "No skill matches “" + q + "”."
			}
			return tui.Waiting(s.loaded, s.err, "")
		},
		// Back in view the skills are read again, as a page over it may have changed them, unless a reading asked for since is still under
		// way, as the first is as it first shows
		OnFocus: func(*cards.List) tea.Cmd {
			if !s.loaded || s.landed != s.reading {
				return nil
			}
			return s.reload()
		},
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint { return s.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":     func(l *cards.List, i int) tea.Cmd { return s.use(l, s.rows[i]) },
			"hub.remove":  func(l *cards.List, i int) tea.Cmd { return s.removeRow(l, s.rows[i]) },
			"hub.add":     func(*cards.List, int) tea.Cmd { return s.findSkills() },
			"hub.refresh": func(*cards.List, int) tea.Cmd { return s.readAgain() },
		},
	})
	s.root.ToggleDetail()
	hub, cmd := s.kit.Show(Screen, s.root)
	s.hub = hub
	hub.OnClose(s.discardWaiting)
	s.options = configapp.NewRows(s.kit, hub, s.settings, s.profile)
	s.options.Watch(s.root)
	hub.Busy("Reading the skills...")
	// The skills and the options are read side by side, so options that can't be read leave the skills shown. What the argument opens
	// over the page opens once what it shows is read: a section of the options once they are, anything else once the skills are
	argument = strings.TrimSpace(argument)
	if strings.HasPrefix(argument, sectionOf) {
		return tea.Batch(cmd, s.read(nil), s.options.Load(func() tea.Cmd { return s.slash(argument) }))
	}
	return tea.Batch(cmd, s.options.Load(nil), s.read(func() tea.Cmd { return s.slash(argument) }))
}

// What /skills opens over the page: a view, a verb of the skill hub, a page a search of Settings found, or the skills found by the words
func (s *screen) slash(argument string) tea.Cmd {
	word, rest := verb(argument)
	switch {
	case word == "" || word == "list":
		return nil
	case word == "hub":
		return s.findSkills()
	case word == "bundles":
		return s.bundles()
	case word == "sources":
		return s.sources()
	case word == "trusted":
		return s.trusted()
	case word == changedArg:
		return s.changed()
	case word == heldArg || word == "waiting":
		return s.heldPage()
	case word == "browse":
		n, ok := pageNumber(rest)
		if !ok {
			return tea.Batch(s.findSkills(), s.hub.Fail("The page is a number from 1 up, such as /skills browse 2."))
		}
		s.page = n
		return s.findSkills()
	case word == "search":
		if rest == "" {
			return tea.Batch(s.findSkills(), s.hub.Fail("Say what to search for, such as /skills search pdf."))
		}
		s.query = rest
		return s.findSkills()
	case word == "install":
		identifier, name, category := installArgs(rest)
		if identifier == "" {
			return tea.Batch(s.findSkills(), s.hub.Fail("Give the skill to install, such as /skills install pdf-tools."))
		}
		return tea.Batch(s.findSkills(), s.install(identifier, name, category, s.reload))
	case word == "inspect":
		if rest == "" {
			return s.hub.Fail("Give the skill to read, such as /skills inspect pdf-tools.")
		}
		return s.inspect(rest)
	case strings.HasPrefix(word, categoryOf):
		return s.categoryPage(strings.TrimPrefix(argument, categoryOf))
	case strings.HasPrefix(word, skillOf):
		name := strings.TrimPrefix(argument, skillOf)
		if s.skill(name) == nil {
			return s.hub.Fail("Skill not found: " + name)
		}
		return s.skillPage(name)
	case strings.HasPrefix(word, bundleOf):
		return tea.Batch(s.bundles(), s.bundlePage(strings.TrimPrefix(argument, bundleOf)))
	case strings.HasPrefix(word, sectionOf):
		return s.sectionPage(strings.TrimPrefix(argument, sectionOf))
	}
	s.root.Filter(argument)
	return nil
}

// status returns the frame's trailer: the folder new skills go in, whether the agent writes them or you add them by hand.
func (s *screen) status() string {
	if folder := s.state.GetCreateDir(); folder != "" {
		return "New skills go in " + folder
	}
	return ""
}

// Reads the skills, the bundles and the sources again
func (s *screen) reload() tea.Cmd { return s.read(nil) }

// read reads the skills, the bundles and the sources again, then runs then. Reads asked for while one is in flight can end in any order, so
// only the last read asked for is shown, and the other reads' thens run after it. A failed read raises its reason as a toast when a then
// waits on it and on the first failure after a good read, so the reads on focus do not repeat it.
func (s *screen) read(then func() tea.Cmd) tea.Cmd {
	scope := s.scope()
	s.reading++
	mine := s.reading
	if then != nil {
		s.thens = append(s.thens, then)
	}
	return tui.Async(func() func() tea.Cmd {
		ctx := s.kit.Env.Ctx
		response, err := s.service.List(ctx, &skillsv1.ListRequest{Scope: scope, Surface: surface})
		// The bundles and the sources are kept as they were read before when they can't be read now
		var bundles *skillsv1.BundlesResponse
		var taps *skillsv1.TapsResponse
		var bundlesErr, tapsErr error
		if err == nil {
			bundles, bundlesErr = s.service.Bundles(ctx, &skillsv1.BundlesRequest{Scope: scope})
			taps, tapsErr = s.service.Taps(ctx, &skillsv1.TapsRequest{Scope: scope})
		}
		return func() tea.Cmd {
			if mine != s.reading {
				return nil
			}
			// The spinner of the first reading stops with it, a note said since left as it is
			if !s.loaded && s.hub.Waiting() {
				s.hub.Quiet()
			}
			told := err != nil && (s.err == nil || len(s.thens) > 0)
			s.err, s.loaded, s.landed = err, true, mine
			if err == nil {
				s.state = response
				if bundlesErr == nil {
					s.bundled, s.bundleDir = bundles.GetBundles(), bundles.GetDir()
				}
				if tapsErr == nil {
					s.taps = taps.GetTaps()
				}
				s.derive()
			}
			s.gen++
			s.refresh()
			thens := s.thens
			s.thens = nil
			cmds := make([]tea.Cmd, 0, len(thens)+1)
			if told {
				cmds = append(cmds, s.hub.Fail(tui.Reason(err)))
			}
			for _, then := range thens {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

// Shows the skills as last read on the page and on every page opened over it
func (s *screen) refresh() {
	s.root.Refresh()
	s.views.Refresh()
	if s.after != nil {
		s.after()
		s.after = nil
	}
}

// Scans the skills folders again and says which slash commands came and went once the page shows the skills read again
func (s *screen) readAgain() tea.Cmd {
	s.hub.Busy("Reading the skills again...")
	request := &skillsv1.ReloadRequest{Scope: s.scope()}
	return tui.Call(s.hub, func() (*skillsv1.ReloadResponse, error) {
		return s.service.Reload(s.kit.Env.Ctx, request)
	}, func(response *skillsv1.ReloadResponse) tea.Cmd {
		return tea.Batch(s.read(func() tea.Cmd { return s.hub.Done(reloaded(response)) }), s.options.Load(nil))
	})
}

// Keeps what the views look up in the skills just read, so no view scans or sorts them as it is drawn
func (s *screen) derive() {
	skills := s.state.GetSkills()
	s.byName = make(map[string]*skillsv1.Skill, len(skills))
	s.byCategory = map[string][]*skillsv1.Skill{}
	s.fromHub = nil
	var edited, made []*skillsv1.Skill
	for _, skill := range skills {
		if _, known := s.byName[skill.GetName()]; !known {
			s.byName[skill.GetName()] = skill
		}
		s.byCategory[skill.GetCategory()] = append(s.byCategory[skill.GetCategory()], skill)
		switch source := skill.GetSource(); {
		case source == "hub":
			s.fromHub = append(s.fromHub, skill)
		case source == "builtin" && skill.GetModified():
			edited = append(edited, skill)
		case source == "local" || source == "create_dir":
			made = append(made, skill)
		}
	}
	s.mine = append(edited, made...)
	s.named = make(map[string]string, len(s.byCategory))
	for category, list := range s.byCategory {
		slices.SortStableFunc(list, func(a, b *skillsv1.Skill) int { return strings.Compare(a.GetName(), b.GetName()) })
		names := make([]string, len(list))
		for i, skill := range list {
			names[i] = skill.GetName()
		}
		s.named[category] = strs.And(names)
	}
	s.categories = make(map[string]*skillsv1.Category, len(s.state.GetCategories()))
	s.ordered = make([]*skillsv1.Skill, 0, len(skills))
	for _, category := range s.state.GetCategories() {
		if _, known := s.categories[category.GetName()]; known {
			continue
		}
		s.categories[category.GetName()] = category
		s.ordered = append(s.ordered, s.byCategory[category.GetName()]...)
	}
}

// Skill of the name as last read, nil for none
func (s *screen) skill(name string) *skillsv1.Skill { return s.byName[name] }

// Category of the name as last read, nil for none
func (s *screen) category(name string) *skillsv1.Category { return s.categories[name] }

// Skills of a category by name, in the order of their names, which the caller only reads
func (s *screen) skillsOf(category string) []*skillsv1.Skill { return s.byCategory[category] }

// Cells of the rows of the page, the rows kept in s.rows. Every skill while searched, made once for each reading and each theme. Otherwise
// the categories, what the page opens and the options, handed back as the very cells made before while they read the same, so the list
// keeps what it sifted, measured and painted
func (s *screen) pageCells(searching bool) [][]string {
	look := s.kit.Env.Theme.ID()
	if searching {
		if c := &s.searched; !c.ok || c.gen != s.gen || c.look != look {
			rows := s.order(true)
			*c = cached{ok: true, gen: s.gen, look: look, rows: rows, cells: s.cellsOf(rows)}
		}
		s.rows = s.searched.rows
		return s.searched.cells
	}
	rows := s.order(false)
	cells := s.cellsOf(rows)
	same := func(a, b []string) bool { return slices.Equal(a, b) }
	if c := &s.listed; !c.ok || c.gen != s.gen || c.look != look || !slices.EqualFunc(cells, c.cells, same) {
		*c = cached{ok: true, gen: s.gen, look: look, rows: rows, cells: cells}
	}
	s.rows = s.listed.rows
	return s.listed.cells
}

// Cells of each of the rows
func (s *screen) cellsOf(rows []row) [][]string {
	cells := make([][]string, len(rows))
	for i, r := range rows {
		cells[i] = s.cells(r)
	}
	return cells
}

// Rows of the page once the skills are read: the categories, what the page opens, the options and the sections of options and the row of
// the advanced ones. While searched, every skill, each with its state
func (s *screen) order(searching bool) []row {
	if !s.loaded || s.err != nil {
		return nil
	}
	var rows []row
	if searching {
		rows = make([]row, len(s.ordered))
		for i, skill := range s.ordered {
			rows[i] = row{skill: skill, words: skill.GetDescription() + " " + skill.GetCategoryTitle(), about: described(skill.GetDescription())}
		}
		return rows
	}
	for _, category := range s.state.GetCategories() {
		rows = append(rows, row{category: category})
	}
	for _, a := range s.acts() {
		rows = append(rows, row{act: a})
	}
	everyday, _ := s.options.Section(skillsconfig.Key)
	for _, setting := range everyday {
		rows = append(rows, row{setting: setting})
	}
	for _, key := range sections {
		if s.holds(key) {
			rows = append(rows, row{section: key})
		}
	}
	if _, _, ok := s.options.Advanced(skillsconfig.Key); ok {
		rows = append(rows, row{advanced: true})
	}
	return rows
}

// Whether a section of options holds a setting to change
func (s *screen) holds(key string) bool {
	if s.options.Info(key) == nil {
		return false
	}
	everyday, advanced := s.options.Own(key)
	return len(everyday)+len(advanced) > 0
}

// What the page opens and does besides the categories: finding skills, the bundles, the sources, the trusted projects, trusting the project
// of the session while it is not, and the skills you changed
func (s *screen) acts() []*act {
	out := []*act{
		{title: "Find skills", about: "Browse, search and install skills from the skill hub registries.", verb: "open", opens: true,
			run: func(*cards.List) tea.Cmd { return s.findSkills() }},
		{title: "Bundles", value: strs.Count(len(s.bundled), "bundle"), about: "Several skills loaded at once with one slash command.", verb: "open",
			opens: true, run: func(*cards.List) tea.Cmd { return s.bundles() }},
		{title: "Sources", value: strs.Count(len(s.taps), "source"), about: "GitHub repositories the skill hub searches besides its registries.",
			verb: "open", opens: true, run: func(*cards.List) tea.Cmd { return s.sources() }},
		{title: "Trusted projects", value: strs.Count(len(s.state.GetTrusted()), "folder"), about: "Project folders allowed to provide skills.",
			verb: "open", opens: true, run: func(*cards.List) tea.Cmd { return s.trusted() }},
	}
	if a := s.trustThis(); a != nil {
		out = append(out, a)
	}
	out = append(out, &act{title: "Waiting for approval", value: strs.Count(int(s.state.GetWaiting()), "change"),
		about: "Changes to skills made where nobody could approve them, waiting for your answer.", verb: "open", opens: true,
		run: func(*cards.List) tea.Cmd { return s.heldPage() }})
	return append(out, &act{title: "Skills you changed", value: strs.Count(len(s.yours()), "skill"),
		about: "Built-in skills you edited, and skills you made yourself.", verb: "open", opens: true,
		run: func(*cards.List) tea.Cmd { return s.changed() }})
}

// Trusting the project the session works in, nil while it is trusted or there is none
func (s *screen) trustThis() *act {
	project := s.state.GetProject()
	if project == "" || s.state.GetProjectTrusted() {
		return nil
	}
	about := "Loads the skills that " + project + " keeps in its own folder. It doesn't have any yet."
	if n := int(s.state.GetProjectSkills()); n > 0 {
		about = "Loads the " + strs.Count(n, "skill") + " that " + project + " keeps in its own folder."
	}
	return &act{title: "Trust this project", about: about, verb: "trust", run: func(l *cards.List) tea.Cmd {
		l.Confirm(cards.Question{Text: "Trust " + project + "? Its own skills then load for sessions working in it, and they can tell the agent what to do.",
			Verb: "Trust"}, func() tea.Cmd { return s.trust(project, false, nil) })
		return nil
	}}
}

// Skills you changed or made: built-in ones you edited, then your own, which the caller only reads
func (s *screen) yours() []*skillsv1.Skill { return s.mine }

// Heading a row is listed under: the categories theirs, what the page opens none so it sits with them, the options theirs, a skill found
// none
func (s *screen) group(r row) string {
	switch {
	case r.category != nil:
		return categoriesGroup
	case r.setting != nil, r.section != "", r.advanced:
		return optionsGroup
	}
	return ""
}

// Cells of a row: its name, the mark of a changed value or of a row that opens, and its state or value
func (s *screen) cells(r row) []string {
	t := s.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case r.category != nil:
		return []string{r.category.GetTitle(), "", r.category.GetState()}
	case r.skill != nil:
		sep := " " + t.Glyphs.Forward + " "
		return []string{render.Dim(r.skill.GetCategoryTitle()+sep, t) + r.skill.GetName(), "", skillState(r.skill.GetShown(), t)}
	case r.act != nil && r.act.opens:
		return []string{r.act.title, opens, render.Dim(r.act.value, t)}
	case r.act != nil:
		return []string{r.act.title, "", ""}
	case r.setting != nil:
		return s.options.Cells(r.setting)
	case r.section != "":
		return []string{s.options.Info(r.section).GetTitle(), opens, render.Dim(s.inside(r.section), t)}
	}
	cells, _, _ := s.options.Advanced(skillsconfig.Key)
	return cells
}

// State of a skill in its words, in the colour of what it means
func skillState(state string, t theme.Theme) string {
	switch state {
	case "Off":
		return render.Dim(state, t)
	case "Off in this app":
		return render.Warm(state, t)
	}
	return state
}

// How many settings a row that opens a section holds, and how many were changed
func (s *screen) inside(key string) string {
	everyday, advanced := s.options.Own(key)
	all := append(everyday, advanced...)
	changed := 0
	for _, setting := range all {
		if setting.GetSource() == configv1.Source_SOURCE_FILE {
			changed++
		}
	}
	said := strs.Count(len(all), "setting")
	if changed > 0 {
		said += ", " + strconv.Itoa(changed) + " changed"
	}
	return said
}

// Lines under the list about the row in hand, never what the row or the first line says
func (s *screen) detail(r row) []string {
	switch {
	case r.category != nil:
		names := s.named[r.category.GetName()]
		if about := r.category.GetAbout(); about != "" {
			return render.Blocks([]string{described(about)}, []string{render.Dim(names+".", s.kit.Env.Theme)})
		}
		return []string{names + "."}
	case r.skill != nil:
		return []string{r.about}
	case r.act != nil:
		return []string{r.act.about}
	case r.setting != nil:
		return s.options.Detail(r.setting)
	case r.section != "":
		return []string{described(s.options.Info(r.section).GetDescription())}
	}
	return nil
}

// Buttons for the row in hand: what enter does, uninstall on a skill from the hub, reset on a changed option, then find skills
func (s *screen) hints(i int) []wm.Hint {
	find := wm.Hint{Action: "hub.add", Label: "browse"}
	if i < 0 || i >= len(s.rows) {
		return []wm.Hint{find}
	}
	switch r := s.rows[i]; {
	case r.skill != nil:
		hints := []wm.Hint{{Action: "hub.use", Label: "open"}}
		if r.skill.GetSource() == "hub" {
			hints = append(hints, wm.Hint{Action: "hub.remove", Label: "uninstall"})
		}
		return append(hints, find)
	case r.act != nil:
		return []wm.Hint{{Action: "hub.use", Label: r.act.verb}, find}
	case r.setting != nil:
		return append(s.options.Hints(r.setting), find)
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}, find}
}

// What enter does on a row
func (s *screen) use(l *cards.List, r row) tea.Cmd {
	switch {
	case r.category != nil:
		return s.categoryPage(r.category.GetName())
	case r.skill != nil:
		return s.skillPage(r.skill.GetName())
	case r.act != nil:
		return r.act.run(l)
	case r.setting != nil:
		return s.options.Change(r.setting)
	case r.section != "":
		return s.sectionPage(r.section)
	}
	_, open, _ := s.options.Advanced(skillsconfig.Key)
	return open()
}

// What ctrl+d does on a row: uninstalls a skill from the hub after a question, or puts a changed option back to its default
func (s *screen) removeRow(l *cards.List, r row) tea.Cmd {
	switch {
	case r.skill != nil && r.skill.GetSource() == "hub":
		return s.uninstall(l, r.skill)
	case r.setting != nil:
		return s.options.Reset(l, r.setting)
	}
	return nil
}

// What a reload changed, in a sentence or two
func reloaded(response *skillsv1.ReloadResponse) string {
	if len(response.GetAdded())+len(response.GetRemoved()) == 0 {
		return "Reloaded skills. The list of slash commands is unchanged."
	}
	var parts []string
	for _, group := range []struct {
		label    string
		commands []*skillsv1.Command
	}{{"Added", response.GetAdded()}, {"Removed", response.GetRemoved()}} {
		if len(group.commands) == 0 {
			continue
		}
		names := make([]string, len(group.commands))
		for i, c := range group.commands {
			names[i] = "/" + c.GetName()
		}
		parts = append(parts, group.label+": "+strings.Join(names, ", ")+".")
	}
	return "Reloaded skills. " + strings.Join(parts, " ")
}

// The verb of /skills and the rest of its line
func verb(argument string) (string, string) {
	word, rest, _ := strings.Cut(strings.TrimSpace(argument), " ")
	return word, strings.TrimSpace(rest)
}

// Skill, name and category of the line of /skills install
func installArgs(rest string) (string, string, string) {
	fields := strings.Fields(rest)
	var identifier, name, category string
	for i := 0; i < len(fields); i++ {
		switch fields[i] {
		case "--name", "--category":
			if i+1 < len(fields) {
				if fields[i] == "--name" {
					name = fields[i+1]
				} else {
					category = fields[i+1]
				}
				i++
			}
		default:
			if identifier == "" {
				identifier = fields[i]
			}
		}
	}
	return identifier, name, category
}

// Page number of /skills browse, false when it is no positive number
func pageNumber(text string) (int, bool) {
	if text == "" {
		return 1, true
	}
	n, err := strconv.Atoi(text)
	return n, err == nil && n >= 1
}

// Text an author wrote, such as a skill's description, as one line that ends as a sentence
func described(text string) string {
	return strs.Full(strs.Line(text))
}
