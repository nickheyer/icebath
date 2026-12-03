package app

import (
	"context"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	"github.com/nickheyer/icebath/v2/internal/setup"
	setupconfig "github.com/nickheyer/icebath/v2/internal/setup/config"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	setupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/setup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the first run, which /setup opens
const Screen = "setup"

// Keymap context of the steps of the first run, and its actions
const stepsContext = "setup"

var stepKeys = []keys.Action{
	{ID: "setup.open", Context: stepsContext, Label: "open", Doc: "Open the page of the step in hand", Default: []string{"enter"}},
	{ID: "setup.skip", Context: stepsContext, Label: "skip", Doc: "Skip the step in hand, or take its skip back", Default: []string{"s"}},
	{ID: "setup.try", Context: stepsContext, Label: "try", Doc: "Try the selected step",
		Default: []string{"t"}},
	{ID: "setup.next", Context: stepsContext, Label: "next", Doc: "Go to the next step that waits", Default: []string{"n"}},
	{ID: "setup.finish", Context: stepsContext, Label: "finish", Doc: "End the first run, which then opens only when you type /setup",
		Default: []string{"f"}},
}

// Words of /setup that are no step: start over, and end the first run
const (
	again  = "again"
	finish = "finish"
)

// What each way through the first run is called and what it shows
var wayWords = map[string][2]string{
	firstrun.Quick:  {"Quick", "The language, the model and what is on but lacks something"},
	firstrun.Full:   {"Every step", "Each step in turn, those set up already listed as such"},
	firstrun.Blank:  {"Blank slate", "What icebath needs, then all but the basics turned off"},
	firstrun.Import: {"Bring another agent's setup", "What icebath needs, and the setup of another agent program found here"},
}

type screens struct {
	host *app.App
}

// Registers the first run: the steps every feature offers as one screen, /setup, opened by itself as the app starts while it is due
func Register(host *app.App) {
	host.Register(screens{host: host})
}

func (s screens) Screens(conn *connect.Client) []tui.Screen {
	f := &firstRun{host: s.host, service: setupv1connect.NewSetupServiceClient(conn), settings: configv1connect.NewConfigServiceClient(conn),
		open: true, proofs: map[string]proof{}}
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupApp,
		Order:   5,
		Title:   "Set up icebath",
		Short:   "Go through the steps of setting icebath up",
		Slash:   []string{"setup"},
		Usage:   "[step|" + strings.Join(firstrun.Ways, "|") + "|" + again + "|" + finish + "]",
		Actions: stepKeys,
		Where:   map[string]string{stepsContext: "steps of setting icebath up"},
		Open:    f.show,
		Follows: map[string]func(*tui.Kit, string) tea.Cmd{
			setupconfig.Open: func(_ *tui.Kit, value string) tea.Cmd {
				f.open = app.On(value)
				return nil
			},
			// The window opened, or switched to another profile: the first run of the profile opens by itself while it is due
			profileconfig.Active: func(kit *tui.Kit, _ string) tea.Cmd { return f.due(kit) },
		},
	}}
}

// What a try of a step found while the screen was up
type proof struct {
	worked bool
	said   string
}

// One row of the screen: the way chosen, or a step
type row struct {
	way  bool
	step firstrun.Row
}

// The first run of the window's profile as the screen shows it
type firstRun struct {
	host     *app.App
	service  setupv1connect.SetupServiceClient
	settings configv1connect.ConfigServiceClient
	// Open by itself says so
	open bool
	kit  *tui.Kit
	hub  *cards.Hub
	list *cards.List
	// Steps as last read, those of the window's own computer among them, and the steps of the window alone; the progress, and the plan made
	// of both
	steps, here []firstrun.Step
	progress    firstrun.Progress
	plan        firstrun.Plan
	loaded      bool
	err         error
	shown       []row
	// Step whose page is open over the screen, gone through once the person is back; empty for none
	away string
	// What the tries made since the window opened found, by the id of the step
	proofs map[string]proof
}

// The steps of the profile and of this computer, and the progress, read off the UI loop
func (f *firstRun) fetch(kit *tui.Kit) ([]firstrun.Step, []firstrun.Step, firstrun.Progress, error) {
	response, err := f.service.Plan(kit.Env.Ctx, &setupv1.PlanRequest{})
	if err != nil {
		return nil, nil, firstrun.Progress{}, err
	}
	here := f.host.Steps(kit)
	return append(stepsOf(response.GetSteps()), here...), here, progressOf(response.GetProgress()), nil
}

// due opens the first needed step's page while Open by itself is on and the first run is not finished.
// Every other step waits for /setup.
func (f *firstRun) due(kit *tui.Kit) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		steps, _, progress, err := f.fetch(kit)
		return func() tea.Cmd {
			if err != nil || !f.open || f.hub != nil && kit.WM.ShowsOverlay(f.hub) {
				return nil
			}
			plan := firstrun.Make(steps, progress)
			if plan.Finished || len(plan.Needs) == 0 {
				return nil
			}
			return f.alone(kit, plan.Needs[0])
		}
	})
}

// alone opens a needed step's page by itself over the first window.
// Esc closes it onto the window.
// Any other step opens over the steps list.
func (f *firstRun) alone(kit *tui.Kit, step firstrun.Step) tea.Cmd {
	if step.Setting == "" {
		return f.show(kit, step.ID)
	}
	f.kit = kit
	ctx := context.WithoutCancel(kit.Env.Ctx)
	viewed := tui.Behind(func() func() tea.Cmd {
		f.service.Mark(ctx, &setupv1.MarkRequest{Mark: setup.MarkView, About: step.ID})
		return nil
	})
	return tea.Batch(viewed, configapp.Alone(kit, f.settings, "", step.Setting))
}

// Opens the screen on what the argument names: the step in view, a step by its id with its page opened over it, a way chosen, the first
// run started over, or ended
func (f *firstRun) show(kit *tui.Kit, argument string) tea.Cmd {
	f.kit = kit
	word := strings.ToLower(strings.TrimSpace(argument))
	if word == finish {
		return tui.Async(func() func() tea.Cmd {
			_, err := f.service.Mark(context.WithoutCancel(kit.Env.Ctx), &setupv1.MarkRequest{Mark: setup.MarkFinish})
			return func() tea.Cmd {
				if err != nil {
					return kit.WM.Toast(tui.Reason(err), wm.Warn, wm.DefaultToastTTL)
				}
				return kit.WM.Toast("The first run is finished. /setup opens it again whenever you like.", wm.Success, wm.DefaultToastTTL)
			}
		})
	}
	cmd := f.build(kit)
	switch {
	case word == "":
		return tea.Batch(cmd, f.read(f.current))
	case word == again:
		return tea.Batch(cmd, f.mark(setup.MarkAgain, "", f.current))
	case firstrun.Way(word):
		return tea.Batch(cmd, f.mark(setup.MarkWay, word, func() tea.Cmd { return f.wayChosen(word) }))
	}
	return tea.Batch(cmd, f.read(func() tea.Cmd {
		if at := slices.IndexFunc(f.shown, func(r row) bool { return !r.way && r.step.Step.ID == word }); at >= 0 {
			f.list.Select(at)
			return f.openStep(f.shown[at].step.Step)
		}
		if step, ok := f.find(word); ok {
			return f.openStep(step)
		}
		var ids []string
		for _, step := range f.steps {
			if !step.Found.Absent {
				ids = append(ids, step.ID)
			}
		}
		return f.hub.Fail("There is no step " + word + " here. The steps are " + strs.And(ids) + ".")
	}))
}

// Step of the id among those read, false for none
func (f *firstRun) find(id string) (firstrun.Step, bool) {
	at := slices.IndexFunc(f.steps, func(step firstrun.Step) bool { return step.ID == id && !step.Found.Absent })
	if at < 0 {
		return firstrun.Step{}, false
	}
	return f.steps[at], true
}

// The list of the steps on a hub of its own, which stays beneath the page of a step opened over it and comes back as that page closes
func (f *firstRun) build(kit *tui.Kit) tea.Cmd {
	if f.hub != nil && kit.WM.ShowsOverlay(f.hub) {
		return nil
	}
	t := kit.Env.Theme
	f.list = cards.NewList(kit.Env, cards.ListSpec{
		Title:   "Set up icebath",
		Glyph:   t.Glyphs.Brand,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{stepsContext},
		Primary: "setup.open",
		Columns: []render.Column{{}, {}, {}, {Flex: 1}},
		Intro:   f.intro,
		Rows:    f.rows,
		Detail:  f.detail,
		Empty:   func() string { return tui.Waiting(f.loaded, f.err, "No feature of this icebath has a step to set up.") },
		Hints:   f.hints,
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"setup.open":   f.use,
			"setup.skip":   f.skip,
			"setup.try":    f.tryRow,
			"setup.next":   func(*cards.List, int) tea.Cmd { return f.next() },
			"setup.finish": func(*cards.List, int) tea.Cmd { return f.end() },
		},
		Free: map[string]bool{"setup.next": true, "setup.finish": true},
		// Back from the page of a step: that step is gone through, and one that proves itself is tried at once once it is set up, as the
		// person just chose what it tries
		OnFocus: func(*cards.List) tea.Cmd {
			id := f.away
			if id == "" {
				return nil
			}
			f.away = ""
			return f.mark(setup.MarkGone, id, func() tea.Cmd { return f.back(id) })
		},
	})
	hub, cmd := kit.Show(Screen, f.list)
	hub.Stick()
	f.hub = hub
	hub.OnClose(func() tea.Cmd {
		f.hub, f.list, f.away = nil, nil, ""
		if f.plan.Finished || len(f.plan.Left()) == 0 {
			return nil
		}
		return kit.WM.Toast("The first run waits where you left it. /setup goes on.", wm.Info, wm.DefaultToastTTL)
	})
	return cmd
}

// Reads the steps and the progress anew, then goes on with what follows on the UI loop
func (f *firstRun) read(then func() tea.Cmd) tea.Cmd {
	kit := f.kit
	return tui.Async(func() func() tea.Cmd {
		steps, here, progress, err := f.fetch(kit)
		return func() tea.Cmd {
			f.loaded, f.err = true, err
			if err != nil {
				if f.list != nil {
					f.list.Refresh()
				}
				return nil
			}
			f.steps, f.here, f.progress = steps, here, progress
			f.made()
			if then == nil {
				return nil
			}
			return then()
		}
	})
}

// The plan made of what was read, and the rows shown of it
func (f *firstRun) made() {
	f.plan = firstrun.Make(f.steps, f.progress)
	f.shown = []row{{way: true}}
	for _, step := range f.plan.Shown() {
		f.shown = append(f.shown, row{step: step})
	}
	if f.list != nil {
		f.list.Refresh()
	}
}

// Records what the person did, then goes on with the plan as it stands after it. A first run whose way has nothing left waiting once the
// person moved is finished, so it opens by itself no more
func (f *firstRun) mark(mark, about string, then func() tea.Cmd) tea.Cmd {
	ctx := context.WithoutCancel(f.kit.Env.Ctx)
	return tui.Call(f.hub, func() (*setupv1.PlanResponse, error) {
		return f.service.Mark(ctx, &setupv1.MarkRequest{Mark: mark, About: about})
	}, func(response *setupv1.PlanResponse) tea.Cmd {
		f.loaded, f.err = true, nil
		f.steps, f.progress = append(stepsOf(response.GetSteps()), f.here...), progressOf(response.GetProgress())
		f.made()
		var cmds []tea.Cmd
		if mark != setup.MarkAgain && mark != setup.MarkFinish && f.plan.Current == "" && !f.plan.Finished {
			cmds = append(cmds, f.ended())
		}
		if then != nil {
			cmds = append(cmds, then())
		}
		return tea.Batch(cmds...)
	})
}

// Ends a first run nothing of which waits any more, saying so
func (f *firstRun) ended() tea.Cmd {
	return tea.Batch(f.mark(setup.MarkFinish, "", nil),
		f.hub.Done("Everything of this way is set up, so the first run is finished. /setup opens it again whenever you like."))
}

// Puts the cursor on the step in view
func (f *firstRun) current() tea.Cmd {
	if at := slices.IndexFunc(f.shown, func(r row) bool { return !r.way && r.step.Step.ID == f.plan.Current }); at >= 0 {
		f.list.Select(at)
	}
	return nil
}

// After a way was chosen: the blank slate opens its page, bringing in another agent's setup the page of that step, any other the step in
// view
func (f *firstRun) wayChosen(way string) tea.Cmd {
	var id string
	switch way {
	case firstrun.Blank:
		id = setup.Blanked
	case firstrun.Import:
		for _, step := range f.steps {
			if slices.Contains(step.Ways, firstrun.Import) && !step.Found.Absent {
				id = step.ID
			}
		}
	}
	if step, ok := f.find(id); ok {
		return tea.Batch(f.current(), f.openStep(step))
	}
	return f.current()
}

// Lines above the steps: what the screen is, and how the first run stands
func (f *firstRun) intro() []string {
	lines := []string{"Set icebath up one step at a time. Each step opens its own page and comes back here, and nothing is sent anywhere " +
		"until you choose something there."}
	switch needs := f.plan.Needs; {
	case f.plan.Finished:
		lines = append(lines, "The first run is finished. Change anything here whenever you like.")
	case len(needs) > 0:
		var titles []string
		for _, step := range needs {
			titles = append(titles, step.Title)
		}
		lines = append(lines, render.Warm("The agent can't reply until "+strs.Lower(strs.And(titles))+" is set up.", f.kit.Env.Theme))
	}
	return lines
}

// Cells of the rows: the way chosen first, then each step with its mark, how it stands and what was found of it
func (f *firstRun) rows() [][]string {
	t := f.kit.Env.Theme
	cells := make([][]string, len(f.shown))
	for i, r := range f.shown {
		if r.way {
			words := wayWords[f.plan.Way]
			cells[i] = []string{"", "Way", words[0], render.Dim(words[1], t)}
			continue
		}
		step := r.step.Step
		said := step.Found.Said
		if tried, ok := f.proofs[step.ID]; ok {
			said = tried.said
		}
		cells[i] = []string{f.markOf(r.step), step.Title, standing(r.step), render.Dim(said, t)}
	}
	return cells
}

// Mark before a step: the one in view, set up, skipped, or waiting
func (f *firstRun) markOf(r firstrun.Row) string {
	g := f.kit.Env.Theme.Glyphs
	switch {
	case r.Step.ID == f.plan.Current:
		return g.Active
	case r.State == firstrun.Done || r.State == firstrun.Gone:
		return g.Done
	case r.State == firstrun.Skipped:
		return g.Skip
	}
	return g.Todo
}

// How a step stands, in words
func standing(r firstrun.Row) string {
	said := map[firstrun.State]string{firstrun.Done: "Set up", firstrun.Gone: "Gone through", firstrun.Skipped: "Skipped",
		firstrun.Due: "To do"}[r.State]
	switch {
	case r.State == firstrun.Due && r.Step.Needed:
		said = "Needed"
	case r.State == firstrun.Due && r.Step.Found.Lacks:
		said = "Lacks something"
	}
	switch {
	case r.Proved:
		said += ", works"
	case r.Step.Proves && (r.State == firstrun.Done || r.State == firstrun.Gone):
		said += ", not tried"
	}
	return said
}

// What the row in hand is about: what the step is for, what was found, what can be taken, and what a try found
func (f *firstRun) detail(i int) []string {
	if i < 0 || i >= len(f.shown) {
		return nil
	}
	if f.shown[i].way {
		return []string{wayWords[f.plan.Way][1] + ". Enter picks another way."}
	}
	step := f.shown[i].step.Step
	lines := []string{step.About}
	if step.Found.Said != "" {
		lines = append(lines, step.Found.Said)
	}
	if len(step.Found.Offers) > 0 {
		lines = append(lines, "Found here: "+strs.And(step.Found.Offers)+".")
	}
	if tried, ok := f.proofs[step.ID]; ok {
		lines = append(lines, tried.said)
	}
	return lines
}

// Buttons of the row in hand
func (f *firstRun) hints(_ *cards.List, i int) []wm.Hint {
	if i < 0 || i >= len(f.shown) {
		return []wm.Hint{{Action: "setup.next"}, {Action: "setup.finish"}}
	}
	if f.shown[i].way {
		return []wm.Hint{{Action: "setup.open", Label: "change"}, {Action: "setup.next"}, {Action: "setup.finish"}}
	}
	r := f.shown[i].step
	hints := []wm.Hint{{Action: "setup.open", Label: "open"}}
	if r.State == firstrun.Skipped {
		hints = append(hints, wm.Hint{Action: "setup.skip", Label: "take back the skip"})
	} else {
		hints = append(hints, wm.Hint{Action: "setup.skip", Label: "skip"})
	}
	if r.Step.Proves {
		hints = append(hints, wm.Hint{Action: "setup.try", Label: "try"})
	}
	return append(hints, wm.Hint{Action: "setup.next"}, wm.Hint{Action: "setup.finish"})
}

// Enter on a row: the way picked anew, or the page of the step opened over the screen
func (f *firstRun) use(_ *cards.List, i int) tea.Cmd {
	if i < 0 || i >= len(f.shown) {
		return nil
	}
	if f.shown[i].way {
		return f.pickWay()
	}
	return f.openStep(f.shown[i].step.Step)
}

// Picks the way through the first run, which decides the steps it shows
func (f *firstRun) pickWay() tea.Cmd {
	var choices []tui.Choice
	for _, way := range firstrun.Ways {
		choices = append(choices, tui.Choice{ID: way, Title: wayWords[way][0], Detail: wayWords[way][1]})
	}
	return f.kit.PickFrom(f.hub, "Way", []string{"Which steps the first run goes through. Every step stays a row away in any way."}, "choose",
		choices, f.plan.Way, func(choice tui.Choice) tea.Cmd {
			return f.mark(setup.MarkWay, choice.ID, func() tea.Cmd { return f.wayChosen(choice.ID) })
		})
}

// Opens the page of the step over the screen, the step in view from then on: its setting's own control, its area of the settings menu,
// its screen by its slash line, or the blank slate, which the screen shows itself
func (f *firstRun) openStep(step firstrun.Step) tea.Cmd {
	view := f.mark(setup.MarkView, step.ID, nil)
	if step.ID == setup.Blanked {
		return tea.Batch(view, f.blank())
	}
	var page tea.Cmd
	switch {
	case step.Setting != "":
		page = f.kit.Open(configapp.Edit, step.Setting)
	case step.Area != "":
		page = f.kit.Open(configapp.Settings, step.Area)
	case step.Slash != "":
		cmd, ok := f.kit.Slash(step.Slash)
		if !ok {
			return tea.Batch(view, f.hub.Fail(step.Title+" has no page in this window. Type "+step.Slash+" where it has one."))
		}
		page = cmd
	default:
		return tea.Batch(view, f.hub.Fail(step.Title+" has no page to open."))
	}
	f.away = step.ID
	return tea.Batch(view, page)
}

// Back from the page of the step: tried at once when it proves itself and is now set up but was not tried since, else the cursor on the
// step in view
func (f *firstRun) back(id string) tea.Cmd {
	if at := slices.IndexFunc(f.plan.Rows, func(r firstrun.Row) bool { return r.Step.ID == id }); at >= 0 {
		if r := f.plan.Rows[at]; r.Step.Proves && r.Step.Found.Done && !r.Proved {
			return f.try(r.Step)
		}
	}
	return f.current()
}

// Skips the step in hand, or takes its skip back, then goes to the step in view
func (f *firstRun) skip(_ *cards.List, i int) tea.Cmd {
	if i < 0 || i >= len(f.shown) || f.shown[i].way {
		return nil
	}
	r := f.shown[i].step
	if r.State == firstrun.Skipped {
		return f.mark(setup.MarkUnskip, r.Step.ID, nil)
	}
	return f.mark(setup.MarkSkip, r.Step.ID, f.current)
}

// Tries the step in hand when it proves itself
func (f *firstRun) tryRow(_ *cards.List, i int) tea.Cmd {
	if i < 0 || i >= len(f.shown) || f.shown[i].way {
		return nil
	}
	step := f.shown[i].step.Step
	if !step.Proves {
		return f.hub.Fail(step.Title + " has nothing to try.")
	}
	return f.try(step)
}

// Tries the step, such as the model asked for one word, and says what came of it: a step is said to work only once its try worked
func (f *firstRun) try(step firstrun.Step) tea.Cmd {
	f.hub.Busy("Trying " + strs.Lower(step.Title) + "...")
	ctx := context.WithoutCancel(f.kit.Env.Ctx)
	return tui.Call(f.hub, func() (*setupv1.ProveResponse, error) {
		return f.service.Prove(ctx, &setupv1.ProveRequest{Step: step.ID})
	}, func(response *setupv1.ProveResponse) tea.Cmd {
		f.proofs[step.ID] = proof{worked: response.GetWorked(), said: response.GetSaid()}
		said := f.hub.Done(step.Title + " works. " + response.GetSaid())
		if !response.GetWorked() {
			said = f.hub.Fail(step.Title + " does not work yet. " + response.GetSaid())
		}
		return tea.Batch(said, f.read(f.current))
	})
}

// Puts the cursor on the next step that waits after the one in hand
func (f *firstRun) next() tea.Cmd {
	from := ""
	if i := f.list.Index(); i >= 0 && i < len(f.shown) && !f.shown[i].way {
		from = f.shown[i].step.Step.ID
	}
	id := f.plan.Next(from)
	if id == "" {
		return f.hub.Done("Nothing else waits. Finish ends the first run.")
	}
	if at := slices.IndexFunc(f.shown, func(r row) bool { return !r.way && r.step.Step.ID == id }); at >= 0 {
		f.list.Select(at)
	}
	return nil
}

// Ends the first run and closes the screen, saying how to come back
func (f *firstRun) end() tea.Cmd {
	return f.mark(setup.MarkFinish, "", func() tea.Cmd {
		return tea.Batch(f.kit.WM.DismissCard(f.hub),
			f.kit.WM.Toast("The first run is finished. /setup opens it again whenever you like.", wm.Success, wm.DefaultToastTTL))
	})
}

// The blank slate: what it turns off, shown before anything is written, and the row that turns it all off
func (f *firstRun) blank() tea.Cmd {
	t := f.kit.Env.Theme
	var blanks []*setupv1.Blanked
	loaded := false
	var failed error
	var list *cards.List
	list = cards.NewList(f.kit.Env, cards.ListSpec{
		Title:   "Blank slate",
		Glyph:   t.Glyphs.Settings,
		Key:     Screen + ":blank",
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Intro: func() []string {
			return []string{"The blank slate turns off all but the basics, so you turn on what you want. Each comes back on in its own page."}
		},
		Rows: func() [][]string {
			rows := [][]string{{"", "Turn them off", ""}}
			for _, blank := range blanks {
				mark := t.Glyphs.Todo
				if blank.GetAlready() {
					mark = t.Glyphs.Done
				}
				rows = append(rows, []string{mark, blank.GetTitle(), render.Dim(blank.GetSaid(), t)})
			}
			return rows
		},
		Empty: func() string { return tui.Waiting(loaded, failed, "") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i == 0 {
				return []wm.Hint{{Action: "hub.use", Label: "turn them off"}}
			}
			return []wm.Hint{}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i != 0 {
					return nil
				}
				f.hub.Busy("Turning them off...")
				ctx := context.WithoutCancel(f.kit.Env.Ctx)
				return tui.Call(f.hub, func() (*setupv1.BlankResponse, error) {
					return f.service.Blank(ctx, &setupv1.BlankRequest{Apply: true})
				}, func(response *setupv1.BlankResponse) tea.Cmd {
					blanks = response.GetBlanks()
					list.Refresh()
					return tea.Batch(f.hub.Done(response.GetSaid()), f.hub.Close(list), f.read(f.current))
				})
			},
		},
	})
	ctx := f.kit.Env.Ctx
	return tea.Batch(f.hub.Push(list), tui.AsyncTo(list, func() func() tea.Cmd {
		response, err := f.service.Blank(ctx, &setupv1.BlankRequest{})
		return func() tea.Cmd {
			loaded, failed, blanks = true, err, response.GetBlanks()
			return nil
		}
	}))
}

// Steps as the service sends them
func stepsOf(steps []*setupv1.Step) []firstrun.Step {
	out := make([]firstrun.Step, 0, len(steps))
	for _, step := range steps {
		found := step.GetFound()
		out = append(out, firstrun.Step{ID: step.GetId(), Title: step.GetTitle(), About: step.GetAbout(), Order: int(step.GetOrder()),
			Needed: step.GetNeeded(), First: step.GetFirst(), Ways: step.GetWays(), Setting: step.GetSetting(), Area: step.GetArea(),
			Slash: step.GetSlash(), Here: step.GetHere(), Proves: step.GetProves(), Found: firstrun.Found{Done: found.GetDone(),
				Lacks: found.GetLacks(), Absent: found.GetAbsent(), Said: found.GetSaid(), Offers: found.GetOffers()}})
	}
	return out
}

// Progress as the service sends it
func progressOf(progress *setupv1.Progress) firstrun.Progress {
	out := firstrun.Progress{Way: progress.GetWay(), At: progress.GetAt(), Skipped: progress.GetSkipped(), Gone: progress.GetGone(),
		Proved: progress.GetProved()}
	if progress.GetStarted() != nil {
		out.Started = progress.GetStarted().AsTime()
	}
	if progress.GetFinished() != nil {
		out.Finished = progress.GetFinished().AsTime()
	}
	return out
}
