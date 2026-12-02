package app

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/rs/zerolog/log"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	host "github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// First line of the page, what the area is
const intro = "Extensions add tools, commands, hooks, skills, widgets and styles. Each profile installs its own."

// Wait before a watch of the extensions the server ended is taken up again
const rewatch = 2 * time.Second

// Headings of the page
const (
	installedGroup = "Installed"
	moreGroup      = "More"
	optionsGroup   = "Options"
)

// The page of the extensions of one profile: every installed extension with how it stands, installing one, checking for updates, each
// extension's own page, and the options of the area
type extensions struct {
	kit      *tui.Kit
	service  extensionsv1connect.ExtensionServiceClient
	settings configv1connect.ConfigServiceClient
	// The doctor, whose checks of extensions the page of the doctor of extensions runs
	doctor doctorv1connect.DoctorServiceClient
	// Profile whose extensions are shown, the one in use when empty
	profile string
	shelf   *widgets
	hub     *cards.Hub
	list    *cards.List
	options *configapp.Rows
	rows    []*extensionsv1.Extension
	// The profile runs in safe mode, so no extension loads
	safe   bool
	loaded bool
	failed error
	shown  []row
	views  cards.Watched
	// Extension put in hand once the rows are read again
	focus string
	// Reviews fetched and neither installed nor turned down yet, by token, let go of as the page closes
	waiting map[string]bool
	// Packs read and neither installed nor turned down yet, by token, let go of as the page closes
	packsWaiting map[string]bool
	// Ends the watch of the extensions while the page shows, nil while nothing watches them
	unwatch context.CancelFunc
	// Count of the answers taken of how the extensions stand, from a read or the watch, so a read that answers after a newer one was taken
	// leaves that one in place
	taken uint64
	// The page is leaving the screen, so a view it puts back on top as it lets go of what it started reads and watches nothing
	closing bool
}

// Row of the page: an extension, the row that installs one, something done to every extension, an option or the row of the advanced options
type row struct {
	extension *extensionsv1.Extension
	install   bool
	act       *step
	setting   *configv1.Setting
	advanced  bool
}

type step struct {
	title, about, verb string
	run                func(l *cards.List) tea.Cmd
}

func (s *extensions) open(argument string) tea.Cmd {
	s.shelf.adopt(s.kit)
	s.waiting, s.packsWaiting = map[string]bool{}, map[string]bool{}
	s.list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Extensions",
		Glyph:   s.kit.Env.Theme.Glyphs.Ext,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{extensionsContext},
		Primary: "hub.use",
		Pick:    true,
		Search:  "Search extensions",
		Intro: func() []string {
			if s.safe {
				return []string{intro, render.Warm("Safe mode is on, so no extension loads.", s.kit.Env.Theme)}
			}
			return []string{intro}
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			s.shown = s.order()
			cells := make([][]string, len(s.shown))
			for i, r := range s.shown {
				cells[i] = s.cells(r)
			}
			return cells
		},
		Group: func(i int) string { return s.group(s.shown[i]) },
		Words: func(i int) string {
			if e := s.shown[i].extension; e != nil {
				return words(e)
			}
			return ""
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(s.shown) {
				return nil
			}
			return s.explain(s.shown[i], s.list.Cut(i, 2))
		},
		Empty:   func() string { return tui.Waiting(s.loaded, s.failed, "") },
		OnFocus: func(*cards.List) tea.Cmd { return s.back() },
		Free:    map[string]bool{"hub.add": true, "hub.refresh": true, "extensions.update": true},
		Hints:   func(_ *cards.List, i int) []wm.Hint { return s.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":            func(l *cards.List, i int) tea.Cmd { return s.use(l, s.shown[i]) },
			"extensions.toggle":  s.with(s.toggle),
			"extensions.verify":  s.with(s.verify),
			"extensions.restart": s.with(s.restart),
			"extensions.update": func(_ *cards.List, i int) tea.Cmd {
				if i >= 0 && i < len(s.shown) && s.shown[i].extension != nil {
					return s.update(s.shown[i].extension.GetName())
				}
				return s.checkUpdates()
			},
			"hub.remove":  func(l *cards.List, i int) tea.Cmd { return s.removeRow(l, s.shown[i]) },
			"hub.add":     func(*cards.List, int) tea.Cmd { return s.install("") },
			"hub.refresh": func(*cards.List, int) tea.Cmd { return s.refresh() },
		},
	})
	expanded := s.list.ToggleDetail()
	hub, cmd := s.kit.Show(Screen, s.list)
	s.hub = hub
	hub.OnClose(s.letGo)
	// Watching from before the page shows, so the views it shows first read nothing more than the read below
	s.follow()
	s.options = configapp.NewRows(s.kit, hub, s.settings, s.profile)
	s.options.Watch(s.list)
	argument = strings.TrimSpace(argument)
	then := func() tea.Cmd {
		verb, rest, _ := strings.Cut(argument, " ")
		rest = strings.TrimSpace(rest)
		switch verb {
		case "":
			return nil
		case "install", "add":
			return s.install(rest)
		case "updates", "update":
			if rest != "" {
				return s.update(rest)
			}
			return s.checkUpdates()
		case "pack", "packs":
			if rest != "" {
				return s.showPack(s.kit.Flow(s.hub, "Install a pack"), rest, func() tea.Cmd { return nil })
			}
			return s.packsPage()
		case "validate":
			if rest != "" {
				return s.validate(s.kit.Flow(s.hub, "Validate an extension or a pack"), rest)
			}
			return s.askValidate()
		case "doctor":
			return s.doctorPage()
		case "project", "projects":
			return s.projectsPage()
		}
		if e := s.find(argument); e != nil {
			return s.page(e.GetName())
		}
		return s.install(argument)
	}
	return tea.Batch(expanded, cmd, s.options.Load(nil), s.read("", then))
}

// Rows of the page: the installed extensions, installing one, checking for updates, then the options and the row of the advanced ones
func (s *extensions) order() []row {
	if !s.loaded || s.failed != nil {
		return nil
	}
	var rows []row
	for _, e := range s.rows {
		rows = append(rows, row{extension: e})
	}
	rows = append(rows, row{install: true})
	if len(s.rows) > 0 {
		rows = append(rows, row{act: &step{"Check for updates", "Asks the source of each extension for newer files.", "check",
			func(*cards.List) tea.Cmd { return s.checkUpdates() }}})
	}
	rows = append(rows, row{act: &step{"Packs", "Install a pack of extensions, see what one would do, or export yours as one.", "open",
		func(*cards.List) tea.Cmd { return s.packsPage() }}})
	if len(s.rows) > 0 {
		rows = append(rows, row{act: &step{"Doctor", "Checks how the extensions you use stand and repairs what can be repaired.", "check",
			func(*cards.List) tea.Cmd { return s.doctorPage() }}})
	}
	rows = append(rows, row{act: &step{"Validate", "Checks an extension or a pack you write against all an install refuses or warns of.",
		"validate", func(*cards.List) tea.Cmd { return s.askValidate() }}})
	rows = append(rows, row{act: &step{"Extensions of projects", "Those the project of this window keeps, and what you said of others: " +
		"allow, turn on or off, forget.", "open", func(*cards.List) tea.Cmd { return s.projectsPage() }}})
	shown, advanced := s.section(extensionsconfig.Key)
	for _, setting := range shown {
		rows = append(rows, row{setting: setting})
	}
	if advanced {
		rows = append(rows, row{advanced: true})
	}
	return rows
}

// Settings of a section the page shows, the keys left out that it has rows of its own for: the everyday ones, and the advanced ones in
// place while they are too few for a row that opens them, the row wanted when they are not
func (s *extensions) section(key string, leave ...string) (shown []*configv1.Setting, advanced bool) {
	everyday, rare := s.options.Own(key, leave...)
	if _, _, ok := s.options.OwnAdvanced(key, leave...); ok {
		return everyday, true
	}
	return append(everyday, rare...), false
}

func (s *extensions) group(r row) string {
	switch {
	case r.extension != nil:
		return installedGroup
	case r.setting != nil, r.advanced:
		return optionsGroup
	}
	return moreGroup
}

func (s *extensions) cells(r row) []string {
	t := s.kit.Env.Theme
	switch {
	case r.extension != nil:
		return []string{r.extension.GetTitle(), render.Dim(r.extension.GetVersion(), t), painted(r.extension, s.safe, t)}
	case r.install:
		return []string{"Install", render.Dim(t.Glyphs.Forward, t), ""}
	case r.act != nil:
		return []string{r.act.title, "", ""}
	case r.setting != nil:
		return s.options.Cells(r.setting)
	}
	cells, _, _ := s.options.OwnAdvanced(extensionsconfig.Key)
	return cells
}

// State word of an extension in the color of its tone
func painted(e *extensionsv1.Extension, safe bool, t theme.Theme) string {
	word, tone := host.Stands(e, safe)
	switch tone {
	case host.Idle:
		return render.Dim(word, t)
	case host.Heed:
		return render.Warm(word, t)
	case host.Broken:
		return render.Bad(word, t)
	}
	return render.Good(word, t)
}

// Lines under the list about the row in hand
func (s *extensions) explain(r row, cut bool) []string {
	switch {
	case r.extension != nil:
		return s.detail(r.extension, cut)
	case r.install:
		return []string{"From the catalog, GitHub, a git address or a folder of this computer. You see what it may do first."}
	case r.act != nil:
		return []string{r.act.about}
	case r.setting != nil:
		return s.options.Detail(r.setting, cut)
	}
	return []string{"Settings that few people change."}
}

// Lines of an extension's detail: what went wrong, what it is, what it still needs, its update, what it adds and where it came from
func (s *extensions) detail(e *extensionsv1.Extension, cut bool) []string {
	t := s.kit.Env.Theme
	var out []string
	for _, problem := range []string{e.GetProblem(), e.GetFailed()} {
		if problem != "" {
			out = append(out, render.Bad(strs.Full(problem), t))
		}
	}
	if d := e.GetDescription(); d != "" {
		out = append(out, strs.Full(d))
	}
	if missing := e.GetMissing(); len(missing) > 0 {
		out = append(out, render.Warm("Needs "+strs.And(missing)+" set.", t))
	}
	if update := e.GetUpdate(); update != nil {
		out = append(out, render.Warm(strings.TrimSpace(newer(update)+" "+s.press("extensions.update", "updates it")), t))
	}
	if added := adds(e); added != "" && !cut {
		out = append(out, added)
	}
	return append(out, render.Dim(strs.Sentence(origin(e)), t))
}

// Update a check found, as a sentence
func newer(update *extensionsv1.Available) string {
	if from := update.GetFrom(); from != "" {
		return "Update ready, " + host.Short(from) + " to " + host.Short(update.GetTo()) + "."
	}
	return "Update ready, " + host.Short(update.GetTo()) + "."
}

// Sentence saying what the key the action is bound to now does, empty while the action has no key
func (s *extensions) press(action, does string) string {
	key := s.kit.Env.Keys.Display(action)
	if key == "" {
		return ""
	}
	return key + " " + does + "."
}

// What an extension adds, counted by kind, as a sentence, empty when it adds nothing
func adds(e *extensionsv1.Extension) string {
	var parts []string
	for _, kind := range e.GetAdds() {
		if n := len(kind.GetNames()); n > 0 {
			parts = append(parts, strs.Count(n, kind.GetNoun()))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "Adds " + strs.And(parts) + "."
}

// Words a search of the page reads for an extension besides its cells
func words(e *extensionsv1.Extension) string {
	parts := append([]string{e.GetName(), e.GetDescription(), e.GetUrl(), e.GetAuthor()}, e.GetTags()...)
	for _, kind := range e.GetAdds() {
		parts = append(parts, kind.GetNames()...)
	}
	return strings.Join(parts, " ")
}

// Where an extension came from
func origin(e *extensionsv1.Extension) string {
	var from string
	switch e.GetSource() {
	case "catalog":
		from = "From the catalog"
	case "git":
		from = "From " + e.GetUrl()
		if ref := e.GetRef(); ref != "" {
			from += " (" + ref + ")"
		}
	case "folder":
		from = "Copied from " + e.GetUrl()
	default:
		return "Put in the extensions folder by hand"
	}
	if commit := e.GetCommit(); commit != "" {
		from += " at " + host.Short(commit)
	}
	return from
}

// Names of slash commands, each after its slash
func slashed(names []string) []string {
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = "/" + name
	}
	return out
}

// Buttons for the row in hand
func (s *extensions) hints(i int) []wm.Hint {
	add := wm.Hint{Action: "hub.add", Label: "install"}
	if i < 0 || i >= len(s.shown) {
		return []wm.Hint{add}
	}
	switch r := s.shown[i]; {
	case r.extension != nil:
		toggle := "turn on"
		if r.extension.GetOn() {
			toggle = "turn off"
		}
		hints := []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "extensions.toggle", Label: toggle}}
		if r.extension.GetUpdate() != nil {
			hints = append(hints, wm.Hint{Action: "extensions.update", Label: "update"})
		}
		return append(hints, wm.Hint{Action: "hub.remove", Label: "remove"}, add)
	case r.install:
		return []wm.Hint{{Action: "hub.use", Label: "install"}}
	case r.act != nil:
		return []wm.Hint{{Action: "hub.use", Label: r.act.verb}, add}
	case r.setting != nil:
		return append(s.options.Hints(r.setting), add)
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}, add}
}

func (s *extensions) use(l *cards.List, r row) tea.Cmd {
	switch {
	case r.extension != nil:
		return s.page(r.extension.GetName())
	case r.install:
		return s.install("")
	case r.act != nil:
		return r.act.run(l)
	case r.setting != nil:
		return s.options.Change(r.setting)
	}
	if _, open, ok := s.options.OwnAdvanced(extensionsconfig.Key); ok {
		return open()
	}
	return nil
}

func (s *extensions) removeRow(l *cards.List, r row) tea.Cmd {
	switch {
	case r.extension != nil:
		return s.remove(r.extension)
	case r.setting != nil:
		return s.options.Reset(l, r.setting)
	}
	return nil
}

// Action on the extension of the row in hand, nothing on any other row
func (s *extensions) with(act func(e *extensionsv1.Extension) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(s.shown) || s.shown[i].extension == nil {
			return nil
		}
		return act(s.shown[i].extension)
	}
}

func (s *extensions) find(name string) *extensionsv1.Extension {
	for _, e := range s.rows {
		if e.GetName() == name {
			return e
		}
	}
	return nil
}

// Title of the installed extension with the name, the name itself for one not installed
func (s *extensions) title(name string) string {
	if e := s.find(name); e != nil && e.GetTitle() != "" {
		return e.GetTitle()
	}
	return name
}

// Whether the page shows the profile the window runs on, whose extensions the widgets and styles come from
func (s *extensions) inUse() bool {
	return s.profile == "" || s.profile == s.shelf.active
}

func (s *extensions) load(focus string) tea.Cmd { return s.read(focus, nil) }

// Back in view after the page left the screen, which ended its watch: the extensions are read again and watched again. While the watch
// goes on, coming back to a view reads nothing, the watch keeping the rows as they stand
func (s *extensions) back() tea.Cmd {
	if s.closing || s.unwatch != nil {
		return nil
	}
	s.follow()
	return s.load("")
}

// Reads the extensions again, the named one put in hand, then runs then. An answer taken meanwhile, such as from the watch, is newer than
// what the read answers, which then leaves it in place
func (s *extensions) read(focus string, then func() tea.Cmd) tea.Cmd {
	if focus != "" {
		s.focus = focus
	}
	ctx, taken := s.kit.Env.Ctx, s.taken
	return tui.Async(func() func() tea.Cmd {
		response, err := s.service.List(ctx, &extensionsv1.ListRequest{Profile: s.profile})
		if err == nil {
			ordered(response)
		}
		return func() tea.Cmd {
			var cmds []tea.Cmd
			if taken == s.taken {
				cmds = append(cmds, s.take(response, err))
			}
			if then != nil {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

// Puts the extensions of an answer in the order of their titles, off the UI loop as the answer comes
func ordered(response *extensionsv1.ListResponse) {
	slices.SortStableFunc(response.GetExtensions(), func(a, b *extensionsv1.Extension) int {
		return strings.Compare(strings.ToLower(a.GetTitle()), strings.ToLower(b.GetTitle()))
	})
}

// Puts the extensions of an answer in place, put in order already as the answer came, and draws the page and its views again, the one asked
// for put in hand. Those of the profile in use are what the shelf follows
func (s *extensions) take(response *extensionsv1.ListResponse, err error) tea.Cmd {
	s.loaded, s.failed = true, err
	s.taken++
	var cmd tea.Cmd
	if err == nil {
		s.rows, s.safe = response.GetExtensions(), response.GetSafe()
		if s.inUse() {
			cmd = s.shelf.track(s.rows)
		}
	}
	s.list.Refresh()
	s.views.Refresh()
	if s.focus != "" {
		for i, r := range s.shown {
			if r.extension != nil && r.extension.GetName() == s.focus && s.list.Select(i) {
				s.focus = ""
			}
		}
	}
	return cmd
}

// Follows the extensions of the profile until the page leaves the screen, each change of how they stand drawn as it comes; a watch the
// server ended, such as one a restart of it cut, taken up again a moment later so the page never shows a state gone stale. One watch goes on
// at a time
func (s *extensions) follow() {
	if s.unwatch != nil {
		return
	}
	watched, stop := context.WithCancel(s.kit.Env.Ctx)
	s.unwatch = stop
	service, name, kit := s.service, s.profile, s.kit
	go func() {
		for watched.Err() == nil {
			s.watchOnce(watched, service, name, kit)
			select {
			case <-watched.Done():
			case <-time.After(rewatch):
			}
		}
	}()
}

// Ends the watch of the extensions
func (s *extensions) unfollow() {
	if s.unwatch != nil {
		s.unwatch()
		s.unwatch = nil
	}
}

// Follows one watch of the extensions until it ends, each answer put in order as it comes
func (s *extensions) watchOnce(ctx context.Context, service extensionsv1connect.ExtensionServiceClient, name string, kit *tui.Kit) {
	stream, err := service.Watch(ctx, &extensionsv1.WatchRequest{Profile: name})
	if err != nil {
		return
	}
	defer stream.Close()
	for {
		response, err := stream.Receive()
		if err != nil {
			return
		}
		ordered(response)
		kit.Apply(func() tea.Cmd {
			if ctx.Err() != nil {
				return nil
			}
			return s.take(response, nil)
		})
	}
}

// Reads the extensions, their options, their widgets and their styles again
func (s *extensions) refresh() tea.Cmd {
	s.hub.Busy("Reading your extensions…")
	return tea.Batch(s.load(""), s.options.Load(nil), s.shelf.reload(func(found reading) tea.Cmd {
		if problem := found.problem(); problem != "" {
			return s.hub.Fail(problem)
		}
		return s.hub.Done(found.said())
	}))
}

// Turns an extension on or off, whatever follows whether it loads told
func (s *extensions) toggle(e *extensionsv1.Extension) tea.Cmd {
	on, name, title := !e.GetOn(), e.GetName(), e.GetTitle()
	if on {
		s.hub.Busy("Turning " + title + " on…")
	} else {
		s.hub.Busy("Turning " + title + " off…")
	}
	return tui.Call(s.hub, func() (*extensionsv1.TurnResponse, error) {
		return s.service.Turn(s.kit.Env.Ctx, &extensionsv1.TurnRequest{Profile: s.profile, Name: name, On: on})
	}, func(*extensionsv1.TurnResponse) tea.Cmd {
		told := title + " is off. Sessions go without what it adds from now on."
		if on {
			told = title + " is on. Sessions get what it adds from their next reply."
		}
		cmds := []tea.Cmd{s.hub.Done(told), s.load("")}
		if s.inUse() {
			cmds = append(cmds, s.shelf.turned(s.kit, name, on))
		}
		return tea.Batch(cmds...)
	})
}

// Checks that an extension's files are those it was installed with
func (s *extensions) verify(e *extensionsv1.Extension) tea.Cmd {
	name, title := e.GetName(), e.GetTitle()
	s.hub.Busy("Checking " + title + "…")
	return tui.Call(s.hub, func() (*extensionsv1.VerifyResponse, error) {
		return s.service.Verify(s.kit.Env.Ctx, &extensionsv1.VerifyRequest{Profile: s.profile, Name: name})
	}, func(r *extensionsv1.VerifyResponse) tea.Cmd {
		if !r.GetOk() {
			return s.hub.Fail(title + ": " + strs.Full(r.GetReason()) + " Update it to install its files again.")
		}
		return s.hub.Done(title + " has the files it was installed with.")
	})
}

// Whether an extension runs code of its own, rather than being one of files only
func runs(e *extensionsv1.Extension) bool { return e.GetRuntime() != "" }

// Starts an extension's code again, its widgets read again after
func (s *extensions) restart(e *extensionsv1.Extension) tea.Cmd {
	name, title := e.GetName(), e.GetTitle()
	if !runs(e) {
		return s.hub.Fail(title + " has no code to start.")
	}
	s.hub.Busy("Starting " + title + " again…")
	return tui.Async(func() func() tea.Cmd {
		_, err := s.service.Restart(s.kit.Env.Ctx, &extensionsv1.RestartRequest{Profile: s.profile, Name: name})
		return func() tea.Cmd {
			if err != nil {
				return tea.Batch(s.load(""), s.hub.Fail("Couldn't start "+title+" again. "+strs.Full(tui.Reason(err))))
			}
			cmds := []tea.Cmd{s.load(""), s.hub.Done(title + " started again.")}
			if s.inUse() {
				cmds = append(cmds, s.shelf.reload(nil))
			}
			return tea.Batch(cmds...)
		}
	})
}

// Asks the source of every extension for newer files
func (s *extensions) checkUpdates() tea.Cmd {
	s.hub.Busy("Checking for updates…")
	return tui.Call(s.hub, func() (*extensionsv1.CheckUpdatesResponse, error) {
		return s.service.CheckUpdates(s.kit.Env.Ctx, &extensionsv1.CheckUpdatesRequest{Profile: s.profile})
	}, func(r *extensionsv1.CheckUpdatesResponse) tea.Cmd {
		// Each update found with what it goes to
		var titles []string
		for _, update := range r.GetUpdates() {
			title := s.title(update.GetName())
			if to := update.GetAvailable().GetTo(); to != "" {
				title += " (to " + host.Short(to) + ")"
			}
			titles = append(titles, title)
		}
		told := "Every extension is up to date."
		if len(titles) > 0 {
			told = strs.AndMore(titles, 4) + " can be updated."
		}
		if e := r.GetError(); e != "" {
			if len(titles) == 0 {
				told = "The others are up to date."
			}
			return tea.Batch(s.load(""), s.hub.Fail(strs.Full(e)+" "+told))
		}
		return tea.Batch(s.load(""), s.hub.Done(told))
	})
}

// Asks before an extension is removed, and whether its data and settings go too
func (s *extensions) remove(e *extensionsv1.Extension) tea.Cmd {
	name, title := e.GetName(), e.GetTitle()
	f := s.kit.Flow(s.hub, "Remove "+title)
	choices := []tui.Choice{
		{ID: "keep", Title: "Keep its data", Detail: "Installing it again finds its settings and files as they were", Verb: "Remove"},
		{ID: "purge", Title: "Delete its data", Detail: "Its settings and the files it kept go too", Verb: "Remove"},
	}
	return f.PickVerb("Remove "+title+"? What it adds goes with it.", choices, "keep", "Remove", func(choice tui.Choice) tea.Cmd {
		s.hub.Busy("Removing " + title + "…")
		return tui.Call(s.hub, func() (*extensionsv1.RemoveResponse, error) {
			return s.service.Remove(s.kit.Env.Ctx, &extensionsv1.RemoveRequest{Profile: s.profile, Name: name, Purge: choice.ID == "purge"})
		}, func(*extensionsv1.RemoveResponse) tea.Cmd {
			cmds := []tea.Cmd{f.End(), s.hub.PopTo(s.list), s.hub.Done("Removed " + title + "."), s.load(""), s.options.Load(nil)}
			if s.inUse() {
				cmds = append(cmds, s.shelf.reload(nil))
			}
			return tea.Batch(cmds...)
		})
	})
}

// Lets go of what the page started as it leaves the screen: the watch of the extensions, and the reviews the person left without installing
// or turning down. A review let go of can no longer be installed, so the page comes back at its first view
func (s *extensions) letGo() tea.Cmd {
	s.unfollow()
	packs := s.letGoPacks()
	tokens := slices.Collect(maps.Keys(s.waiting))
	clear(s.waiting)
	if len(tokens) == 0 {
		return packs
	}
	s.closing = true
	popped := s.hub.PopTo(s.list)
	s.closing = false
	ctx, service, name := s.kit.Env.Ctx, s.service, s.profile
	return tea.Batch(popped, packs, tui.Async(func() func() tea.Cmd {
		for _, token := range tokens {
			if _, err := service.Cancel(ctx, &extensionsv1.CancelRequest{Profile: name, Token: token}); err != nil {
				log.Warn().Err(err).Msg("A review of an extension was not let go of")
			}
		}
		return func() tea.Cmd { return nil }
	}))
}
