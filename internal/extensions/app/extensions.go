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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// intro is the first page line, which describes extensions
const intro = "Extensions add tools, commands, hooks, skills, widgets and styles. Each profile installs its own."

// rewatch is the wait before the page restarts an extension watch that the server ended
const rewatch = 2 * time.Second

// installedGroup, moreGroup and optionsGroup are the page headings
const (
	installedGroup = "Installed"
	moreGroup      = "More"
	optionsGroup   = "Options"
)

// extensions is the extensions page for one profile: every installed extension with its state, the install row, the update check, a page
// for each extension, and the extension options
type extensions struct {
	kit      *tui.Kit
	service  extensionsv1connect.ExtensionServiceClient
	settings configv1connect.ConfigServiceClient
	// doctor runs the extension checks for the extension doctor page
	doctor doctorv1connect.DoctorServiceClient
	// profile is the profile with the shown extensions, or the profile in use when empty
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
	// focus is the extension that the list selects once the rows are read again
	focus string
	// waiting has the fetched reviews that the user has neither installed nor declined, by token. The page releases them when it closes
	waiting map[string]bool
	// packsWaiting has the read packs that the user has neither installed nor declined, by token. The page releases them when it closes
	packsWaiting map[string]bool
	// unwatch ends the extension watch while the page shows. It is nil while no watch runs
	unwatch context.CancelFunc
	// taken counts the extension state answers taken from a read or the watch, so a read that returns after a newer answer keeps that newer
	// answer in place
	taken uint64
	// closing reports whether the page is leaving the screen, so a view that comes back on top while the page releases its work reads and
	// watches nothing
	closing bool
}

// row is one row on the page: an extension, the install row, an action on every extension, an option, or the advanced options row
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
		Intro:   func() []string { return []string{intro} },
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
			return s.explain(s.shown[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(s.shown) {
				return nil
			}
			if e := s.shown[i].extension; e != nil {
				return []render.Fact{{Label: "Adds", Value: adds(e)}, {Label: "Source", Value: origin(e)}}
			}
			return s.options.Facts(s.shown[i].setting)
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

// order returns the page rows: the installed extensions, the install row, the action rows, then the options and the advanced options row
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
		rows = append(rows, row{act: &step{"Doctor", "Checks your extensions and repairs what can be repaired.", "check",
			func(*cards.List) tea.Cmd { return s.doctorPage() }}})
	}
	rows = append(rows, row{act: &step{"Validate", "Checks an extension or pack you are writing against every install rule.",
		"validate", func(*cards.List) tea.Cmd { return s.askValidate() }}})
	rows = append(rows, row{act: &step{"Project extensions", "Extensions in this window's project, and your decisions for other projects: " +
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

// section returns the settings that the page shows for a section, without the leave keys that have separate rows: the everyday settings,
// plus the advanced settings while they are too few for their own row. advanced reports whether the advanced settings need that row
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
		return []string{r.extension.GetTitle(), "", painted(r.extension, s.safe, t)}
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

// painted returns an extension's state word in its tone's color.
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

// explain returns the lines under the list about the selected row.
func (s *extensions) explain(r row) []string {
	switch {
	case r.extension != nil:
		return s.detail(r.extension)
	case r.setting != nil:
		return s.options.Detail(r.setting)
	}
	return nil
}

// detail returns concisely formatted extension status blocks.
func (s *extensions) detail(e *extensionsv1.Extension) []string {
	t := s.kit.Env.Theme
	var about, notes []string
	if d := e.GetDescription(); d != "" {
		about = []string{strs.Full(d)}
	}
	for _, problem := range []string{e.GetProblem(), e.GetFailed()} {
		if problem != "" {
			notes = append(notes, render.Bad(strs.Full(problem), t))
		}
	}
	if missing := e.GetMissing(); len(missing) > 0 {
		notes = append(notes, render.Warm("Needs "+strs.And(missing)+".", t))
	}
	if update := e.GetUpdate(); update != nil {
		notes = append(notes, render.Warm("Update available.", t))
	}
	return render.Blocks(about, notes)
}

// newer returns an update that a check found, as a sentence.
func newer(update *extensionsv1.Available) string {
	if from := update.GetFrom(); from != "" {
		return "Update ready, " + from + " to " + update.GetTo() + "."
	}
	return "Update ready, " + update.GetTo() + "."
}

// adds returns what an extension adds, counted by kind, and empty text when it adds nothing.
func adds(e *extensionsv1.Extension) string {
	var parts []string
	for _, kind := range e.GetAdds() {
		if n := len(kind.GetNames()); n > 0 {
			parts = append(parts, strs.Count(n, kind.GetNoun()))
		}
	}
	return strs.Capital(strs.And(parts))
}

// words returns the text that the page search matches for an extension besides its cells
func words(e *extensionsv1.Extension) string {
	parts := append([]string{e.GetName(), e.GetDescription(), e.GetUrl(), e.GetAuthor()}, e.GetTags()...)
	for _, kind := range e.GetAdds() {
		parts = append(parts, kind.GetNames()...)
	}
	return strings.Join(parts, " ")
}

// origin describes the extension source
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
		from += " at " + commit
	}
	return from
}

// slashed returns the slash command names with a leading slash
func slashed(names []string) []string {
	out := make([]string, len(names))
	for i, name := range names {
		out[i] = "/" + name
	}
	return out
}

// hints returns the buttons for the selected row
func (s *extensions) hints(i int) []wm.Hint {
	add := wm.Hint{Action: "hub.add", Label: "install"}
	if i < 0 || i >= len(s.shown) {
		return []wm.Hint{add}
	}
	switch r := s.shown[i]; {
	case r.extension != nil:
		toggle := "enable"
		if r.extension.GetOn() {
			toggle = "disable"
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

// with runs act on the extension in the selected row and does nothing on any other row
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

// title returns the title for the installed extension with the name, or the name itself when no such extension is installed
func (s *extensions) title(name string) string {
	if e := s.find(name); e != nil && e.GetTitle() != "" {
		return e.GetTitle()
	}
	return name
}

// inUse reports whether the page shows the window profile, which supplies the widgets and styles from its extensions
func (s *extensions) inUse() bool {
	return s.profile == "" || s.profile == s.shelf.active
}

func (s *extensions) load(focus string) tea.Cmd { return s.read(focus, nil) }

// back reads and watches the extensions again when the page returns after leaving the screen, which ended its watch. While the watch is
// active, returning to the page reads nothing, because the watch keeps the rows current
func (s *extensions) back() tea.Cmd {
	if s.closing || s.unwatch != nil {
		return nil
	}
	s.follow()
	return s.load("")
}

// read reads the extensions again, selects the named one, then runs then. A newer answer that arrived in the meantime, such as from the
// watch, stays in place over the read's answer.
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
			if err != nil {
				cmds = append(cmds, s.hub.Fail(lang.Reason(err)))
			}
			if then != nil {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

// ordered sorts the extensions in an answer by title, off the UI loop when the answer arrives
func ordered(response *extensionsv1.ListResponse) {
	slices.SortStableFunc(response.GetExtensions(), func(a, b *extensionsv1.Extension) int {
		return strings.Compare(strings.ToLower(a.GetTitle()), strings.ToLower(b.GetTitle()))
	})
}

// take shows the extensions from an already sorted answer, draws the page and its views again, and selects the requested extension. The
// shelf follows the extensions for the profile in use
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

// follow watches the profile extensions until the page leaves the screen and draws each state change when it arrives. When the server ends
// a watch, for example during a server restart, follow starts a new watch a moment later so the page never shows a stale state. Only one
// watch runs at a time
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

// unfollow ends the extension watch
func (s *extensions) unfollow() {
	if s.unwatch != nil {
		s.unwatch()
		s.unwatch = nil
	}
}

// watchOnce follows one extension watch until it ends and sorts each answer when it arrives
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

// refresh reads the extensions, their options, their widgets and their styles again
func (s *extensions) refresh() tea.Cmd {
	s.hub.Busy("Reading your extensions...")
	return tea.Batch(s.load(""), s.options.Load(nil), s.shelf.reload(func(found reading) tea.Cmd {
		if problem := found.problem(); problem != "" {
			return s.hub.Fail(problem)
		}
		return s.hub.Done(found.said())
	}))
}

// toggle turns an extension on or off and reports when the change takes effect
func (s *extensions) toggle(e *extensionsv1.Extension) tea.Cmd {
	on, name, title := !e.GetOn(), e.GetName(), e.GetTitle()
	if on {
		s.hub.Busy("Turning " + title + " on...")
	} else {
		s.hub.Busy("Turning " + title + " off...")
	}
	return tui.Call(s.hub, func() (*extensionsv1.TurnResponse, error) {
		return s.service.Turn(s.kit.Env.Ctx, &extensionsv1.TurnRequest{Profile: s.profile, Name: name, On: on})
	}, func(*extensionsv1.TurnResponse) tea.Cmd {
		told := "Turned " + title + " off."
		if on {
			told = "Turned " + title + " on, effective from each session's next reply."
		}
		cmds := []tea.Cmd{s.hub.Done(told), s.load("")}
		if s.inUse() {
			cmds = append(cmds, s.shelf.turned(s.kit, name, on))
		}
		return tea.Batch(cmds...)
	})
}

// verify checks that an extension's files match its installed files.
func (s *extensions) verify(e *extensionsv1.Extension) tea.Cmd {
	name, title := e.GetName(), e.GetTitle()
	s.hub.Busy("Checking " + title + "...")
	return tui.Call(s.hub, func() (*extensionsv1.VerifyResponse, error) {
		return s.service.Verify(s.kit.Env.Ctx, &extensionsv1.VerifyRequest{Profile: s.profile, Name: name})
	}, func(r *extensionsv1.VerifyResponse) tea.Cmd {
		if !r.GetOk() {
			return s.hub.Fail(title + " does not match its installed files: " + strings.TrimSuffix(strs.Full(r.GetReason()), ".") +
				". Update it to install its files again.")
		}
		return s.hub.Done(title + " matches its installed files.")
	})
}

// runs reports whether an extension runs its own code rather than only providing files
func runs(e *extensionsv1.Extension) bool { return e.GetRuntime() != "" }

// restart starts the extension code again and then reads its widgets again
func (s *extensions) restart(e *extensionsv1.Extension) tea.Cmd {
	name, title := e.GetName(), e.GetTitle()
	if !runs(e) {
		return s.hub.Fail(title + " has no code to start.")
	}
	s.hub.Busy("Starting " + title + " again...")
	return tui.Async(func() func() tea.Cmd {
		_, err := s.service.Restart(s.kit.Env.Ctx, &extensionsv1.RestartRequest{Profile: s.profile, Name: name})
		return func() tea.Cmd {
			if err != nil {
				return tea.Batch(s.load(""), s.hub.Fail("Couldn't start "+title+" again. "+strs.Full(lang.Reason(err))))
			}
			cmds := []tea.Cmd{s.load(""), s.hub.Done(title + " started again.")}
			if s.inUse() {
				cmds = append(cmds, s.shelf.reload(nil))
			}
			return tea.Batch(cmds...)
		}
	})
}

// checkUpdates asks the source of every extension for newer files
func (s *extensions) checkUpdates() tea.Cmd {
	s.hub.Busy("Checking for updates...")
	return tui.Call(s.hub, func() (*extensionsv1.CheckUpdatesResponse, error) {
		return s.service.CheckUpdates(s.kit.Env.Ctx, &extensionsv1.CheckUpdatesRequest{Profile: s.profile})
	}, func(r *extensionsv1.CheckUpdatesResponse) tea.Cmd {
		// The toast lists each update with its target version
		var titles []string
		for _, update := range r.GetUpdates() {
			title := s.title(update.GetName())
			if to := update.GetAvailable().GetTo(); to != "" {
				title += " (to " + to + ")"
			}
			titles = append(titles, title)
		}
		told := "Every extension is up to date."
		if len(titles) > 0 {
			told = strs.And(titles) + " can be updated."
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

// remove asks before it removes an extension, and asks whether its data and settings go too
func (s *extensions) remove(e *extensionsv1.Extension) tea.Cmd {
	name, title := e.GetName(), e.GetTitle()
	f := s.kit.Flow(s.hub, "Remove "+title)
	choices := []tui.Choice{
		{ID: "keep", Title: "Keep data", Detail: "Keep settings and files for reinstalling later", Verb: "Remove"},
		{ID: "purge", Title: "Delete its data", Detail: "Delete its settings and stored files too", Verb: "Remove"},
	}
	return f.PickVerb("Remove "+title+"? Everything it adds is removed too.", choices, "keep", "Remove", func(choice tui.Choice) tea.Cmd {
		s.hub.Busy("Removing " + title + "...")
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

// letGo releases the work that the page started when it leaves the screen: the extension watch, and the reviews and packs that the user
// neither installed nor declined. A released review cannot be installed, so the page returns to its first view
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
				log.Warn().Err(err).Msg("An extension review was not released")
			}
		}
		return func() tea.Cmd { return nil }
	}))
}
