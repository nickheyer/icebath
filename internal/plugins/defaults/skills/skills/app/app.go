// Registers the Skills TUI screen, covering categories, skill pages, hub browsing, bundles, sources, trusted projects, and options.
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
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Skills screen ID
const Screen = "skills"

// Keymap context for the skill rows
const context = "skills"

// Surface identifier for per-app skill disablement
const surface = "tui"

// Page section headings
const (
	categoriesGroup = "Categories"
	optionsGroup    = "Options"
)

// Skill option sections displayed as separate subpages, in list order
var sections = []string{skillsconfig.Variables, skillsconfig.Values, hubconfig.Hub}

// Subpage route prefixes accepted by /skills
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
		Usage: "[@profile] [list|hub|bundles|sources|trusted|changed|pending|browse [page]|search <query>|inspect <name>|install <name or url>|" +
			"<query>]",
		Area:  skillsconfig.Key,
		Where: map[string]string{context: "skills page"},
		Actions: []keys.Action{
			{ID: "skills.turn", Context: context, Label: "toggle", Doc: "Turn the selected skill on or off", Default: []string{"t"}},
			// Use ctrl+o to search registries since ctrl+f filters the local list.
			{ID: "skills.search", Context: context, Label: "search", Doc: "Search the skill hub registries", Default: []string{"ctrl+o"}},
		},
		Pages: func(kit *tui.Kit, name string) []tui.Page { return skillPages(kit, service, name) },
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			s := &screen{kit: kit, service: service, settings: settings, packages: programs, profile: name, dir: workDir(kit), waiting: map[string]bool{},
				markdown: render.NewMarkdown()}
			return s.open(rest)
		},
		// Listen for skill secret prompts from app startup (secrets.go).
		Start: func(kit *tui.Kit) tea.Cmd { return listenSecrets(kit, service) },
	}}
}

type screen struct {
	kit      *tui.Kit
	service  skillsv1connect.SkillsServiceClient
	settings configv1connect.ConfigServiceClient
	// Installs Python environments required by skill scripts
	packages packagesv1connect.PackageServiceClient
	// Profile and working directory captured when the screen opens (empty profile uses the active one).
	profile string
	dir     string
	hub     *cards.Hub
	root    *cards.List
	options *configapp.Rows
	// Search, registry and page the skill hub shows
	query  string
	source string
	page   int
	// Staged hub installs awaiting confirmation, keyed by staging ID
	waiting map[string]bool
	// Markdown renderer for SKILL.md previews
	markdown *render.Markdown
	// Last fetched skills state, bundles, and hub taps
	state     *skillsv1.ListResponse
	bundled   []*skillsv1.Bundle
	bundleDir string
	taps      []*skillsv1.SkillTap
	loaded    bool
	err       error
	rows      []row
	// Incremented each time fresh skill data renders so views invalidate row caches
	gen int
	// Precomputed skill and category lookups rebuilt on each load
	byName     map[string]*skillsv1.Skill
	categories map[string]*skillsv1.Category
	byCategory map[string][]*skillsv1.Skill
	named      map[string]string
	ordered    []*skillsv1.Skill
	fromHub    []*skillsv1.Skill
	mine       []*skillsv1.Skill
	// Cached list rows and formatted cells for filtered and default views
	searched, listed cached
	// Open child views refreshed alongside the root screen
	views cards.Watched
	// Optional callback invoked after refresh to select a newly created item
	after func()
	// Tracks in-flight load generation, last rendered generation, and post-load callbacks
	reading int
	landed  int
	thens   []func() tea.Cmd
	// Incremented after hub updates so the updates view re-checks on focus
	updated int
}

// Union row representing a category, skill search hit, action, setting, or option section.
type row struct {
	category     *skillsv1.Category
	skill        *skillsv1.Skill
	words, about string
	act          *act
	setting      *configv1.Setting
	section      string
	advanced     bool
}

// Cached row models and rendered cells stamped with generation and theme ID.
type cached struct {
	ok    bool
	gen   int
	look  theme.ID
	rows  []row
	cells [][]string
}

// Actionable row descriptor with display text, button verb, optional section group, and handler.
type act struct {
	title, value, about, verb string
	opens                     bool
	run                       func(l *cards.List) tea.Cmd
	group                     string
}

// Returns the RPC scope for this screen's profile and working directory.
func (s *screen) scope() *skillsv1.Scope {
	return &skillsv1.Scope{Profile: s.profile, Directory: s.dir}
}

// Returns the current session working directory, or empty if none is active.
func workDir(kit *tui.Kit) string {
	if kit.Env.WorkDir == nil {
		return ""
	}
	return kit.Env.WorkDir()
}

// Opens the Skills screen, loads data, and navigates to any requested subpage.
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
		// Reload skills on focus in case a child page changed them, unless a load is already in flight.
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
	hub.Busy("Loading skills...")
	// Load skills and options concurrently; open the requested target once its backing data arrives.
	argument = strings.TrimSpace(argument)
	if strings.HasPrefix(argument, sectionOf) {
		return tea.Batch(cmd, s.read(nil), s.options.Load(func() tea.Cmd { return s.slash(argument) }))
	}
	return tea.Batch(cmd, s.options.Load(nil), s.read(func() tea.Cmd { return s.slash(argument) }))
}

// Routes /skills command arguments to subviews, hub actions, or search filtering.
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
			return tea.Batch(s.findSkills(), s.hub.Fail("Page must be 1 or greater, such as /skills browse 2."))
		}
		s.page = n
		return s.findSkills()
	case word == "search":
		if rest == "" {
			return tea.Batch(s.findSkills(), s.hub.Fail("Specify a search query, such as /skills search pdf."))
		}
		s.query = rest
		return s.findSkills()
	case word == "install":
		identifier, name, category := installArgs(rest)
		if identifier == "" {
			return tea.Batch(s.findSkills(), s.hub.Fail("Specify a skill to install, such as /skills install pdf-tools."))
		}
		return tea.Batch(s.findSkills(), s.install(identifier, name, category, s.reload))
	case word == "inspect":
		if rest == "" {
			return s.hub.Fail("Specify a skill to inspect, such as /skills inspect pdf-tools.")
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

// status returns the footer showing where new skills are stored.
func (s *screen) status() string {
	if folder := s.state.GetCreateDir(); folder != "" {
		return "New skills go in " + plain(folder)
	}
	return ""
}

// Reloads skills, bundles, and hub sources.
func (s *screen) reload() tea.Cmd { return s.read(nil) }

// read fetches skills, bundles, and sources, keeping only the latest response while draining queued callbacks.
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
		// Preserve previous bundles and taps if refreshing them fails.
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
			// Clear the initial loading indicator once the first response arrives.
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
				cmds = append(cmds, s.hub.Fail(lang.Reason(err)))
			}
			for _, then := range thens {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

// Refreshes the root list, open child views, and any pending selection callback.
func (s *screen) refresh() {
	s.root.Refresh()
	s.views.Refresh()
	if s.after != nil {
		s.after()
		s.after = nil
	}
}

// Reloads skills from disk and reports added or removed slash commands.
func (s *screen) readAgain() tea.Cmd {
	s.hub.Busy("Reloading skills...")
	request := &skillsv1.ReloadRequest{Scope: s.scope()}
	return tui.Call(s.hub, func() (*skillsv1.ReloadResponse, error) {
		return s.service.Reload(s.kit.Env.Ctx, request)
	}, func(response *skillsv1.ReloadResponse) tea.Cmd {
		return tea.Batch(s.read(func() tea.Cmd { return s.hub.Done(reloaded(response)) }), s.options.Load(nil))
	})
}

// Rebuilds name, category, and source indexes from the latest skill list.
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
			names[i] = plain(skill.GetName())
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

// Returns the cached skill by name, or nil.
func (s *screen) skill(name string) *skillsv1.Skill { return s.byName[name] }

// Returns the cached category by name, or nil.
func (s *screen) category(name string) *skillsv1.Category { return s.categories[name] }

// Returns sorted skills in category (read-only).
func (s *screen) skillsOf(category string) []*skillsv1.Skill { return s.byCategory[category] }

// Returns cached row cells for either search mode or the main category view.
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

// Renders table cells for each row.
func (s *screen) cellsOf(rows []row) [][]string {
	cells := make([][]string, len(rows))
	for i, r := range rows {
		cells[i] = s.cells(r)
	}
	return cells
}

// Builds the row list for search results or the default categories and options view.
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

// Reports whether an option section has any visible or advanced settings.
func (s *screen) holds(key string) bool {
	if s.options.Info(key) == nil {
		return false
	}
	everyday, advanced := s.options.Own(key)
	return len(everyday)+len(advanced) > 0
}

// Returns action rows for hub browsing, bundles, sources, trust, pending approvals, and local edits.
func (s *screen) acts() []*act {
	out := []*act{
		{title: "Find skills", about: "Browse, search and install skills from the skill hub registries.", verb: "open", opens: true,
			run: func(*cards.List) tea.Cmd { return s.findSkills() }},
		{title: "Bundles", value: strs.Count(len(s.bundled), "bundle"), about: "Several skills loaded at once with one slash command.", verb: "open",
			opens: true, run: func(*cards.List) tea.Cmd { return s.bundles() }},
		{title: "Sources", value: strs.Count(len(s.taps), "source"), about: "Additional GitHub repositories searched by the skills hub.",
			verb: "open", opens: true, run: func(*cards.List) tea.Cmd { return s.sources() }},
		{title: "Trusted projects", value: strs.Count(len(s.state.GetTrusted()), "folder"), about: "Project folders allowed to provide skills.",
			verb: "open", opens: true, run: func(*cards.List) tea.Cmd { return s.trusted() }},
	}
	if a := s.trustThis(); a != nil {
		out = append(out, a)
	}
	out = append(out, &act{title: "Waiting for approval", value: strs.Count(int(s.state.GetWaiting()), "change"),
		about: "Skill changes queued for your approval.", verb: "open", opens: true,
		run: func(*cards.List) tea.Cmd { return s.heldPage() }})
	return append(out, &act{title: "Skills you changed", value: strs.Count(len(s.yours()), "skill"),
		about: "Modified built-in skills and local skills you created.", verb: "open", opens: true,
		run: func(*cards.List) tea.Cmd { return s.changed() }})
}

// Returns a trust action for the active project directory if untrusted.
func (s *screen) trustThis() *act {
	project := s.state.GetProject()
	if project == "" || s.state.GetProjectTrusted() {
		return nil
	}
	about := "Loads project skills from " + plain(project) + ". No skills found there yet."
	if n := int(s.state.GetProjectSkills()); n > 0 {
		about = "Loads " + strs.Count(n, "project skill") + " from " + plain(project) + "."
	}
	return &act{title: "Trust this project", about: about, verb: "trust", run: func(l *cards.List) tea.Cmd {
		l.Confirm(trusting(project), func() tea.Cmd { return s.trust(project, false, nil) })
		return nil
	}}
}

// Builds the confirmation prompt before trusting a project directory.
func trusting(project string) cards.Question {
	return cards.Question{Text: "Trust " + plain(project) + "? Its local skills will load for sessions in this folder and can instruct the agent.",
		Verb: "Trust"}
}

// Returns edited built-in skills followed by user-created skills (read-only).
func (s *screen) yours() []*skillsv1.Skill { return s.mine }

// Returns the section heading for a row, or empty for ungrouped rows.
func (s *screen) group(r row) string {
	switch {
	case r.category != nil:
		return categoriesGroup
	case r.setting != nil, r.section != "", r.advanced:
		return optionsGroup
	}
	return ""
}

// Renders display columns for a single screen row.
func (s *screen) cells(r row) []string {
	t := s.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case r.category != nil:
		return []string{plain(r.category.GetTitle()), "", plain(r.category.GetState())}
	case r.skill != nil:
		sep := " " + t.Glyphs.Forward + " "
		return []string{render.Dim(plain(r.skill.GetCategoryTitle())+sep, t) + plain(r.skill.GetName()), "", skillState(r.skill.GetShown(), t)}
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

// Styles a skill status label and sanitizes unrecognized states.
func skillState(state string, t theme.Theme) string {
	switch state {
	case "Off":
		return render.Dim(state, t)
	case "Off in this app":
		return render.Warm(state, t)
	}
	return plain(state)
}

// Formats setting and override counts for an option section.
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

// Returns detail lines shown below the list for the selected row.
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

// Returns footer key hints for the selected row.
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

// Handles the primary action for the selected row.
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

// Handles the remove/reset action for the selected row.
func (s *screen) removeRow(l *cards.List, r row) tea.Cmd {
	switch {
	case r.skill != nil && r.skill.GetSource() == "hub":
		return s.uninstall(l, r.skill)
	case r.setting != nil:
		return s.options.Reset(l, r.setting)
	}
	return nil
}

// Summarizes added and removed slash commands after a skill reload.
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

// Splits a /skills command argument into its leading verb and remainder.
func verb(argument string) (string, string) {
	word, rest, _ := strings.Cut(strings.TrimSpace(argument), " ")
	return word, strings.TrimSpace(rest)
}

// Parses positional identifier and --name/--category flags for /skills install.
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

// Parses a 1-based page number for /skills browse.
func pageNumber(text string) (int, bool) {
	if text == "" {
		return 1, true
	}
	n, err := strconv.Atoi(text)
	return n, err == nil && n >= 1
}

// Formats untrusted text as a sanitized single-line sentence.
func described(text string) string {
	return strs.Full(plain(text))
}

// drawable strips terminal escapes, control characters, and bidi/TAG metadata while preserving line breaks.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain normalizes untrusted text to a single sanitized line.
func plain(text string) string {
	return strs.Line(drawable(text))
}

// plainAll applies plain to each string in texts.
func plainAll(texts []string) []string {
	out := make([]string, len(texts))
	for i, text := range texts {
		out[i] = plain(text)
	}
	return out
}
