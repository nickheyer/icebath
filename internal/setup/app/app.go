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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the first run screen that /setup opens.
const Screen = "setup"

// stepsContext is the keymap context for the first run steps.
const stepsContext = "setup"

// stepKeys lists the actions on the first run steps.
var stepKeys = []keys.Action{
	{ID: "setup.open", Context: stepsContext, Label: "open", Doc: "Open the selected setup step", Default: []string{"enter"}},
	{ID: "setup.skip", Context: stepsContext, Label: "skip", Doc: "Skip or restore the selected step", Default: []string{"s"}},
	{ID: "setup.try", Context: stepsContext, Label: "try", Doc: "Try the selected step",
		Default: []string{"t"}},
	{ID: "setup.next", Context: stepsContext, Label: "next", Doc: "Go to the next unfinished step"},
	{ID: "setup.finish", Context: stepsContext, Label: "finish", Doc: "Finish setup (reopen it with /setup)",
		Default: []string{"f"}},
}

// again and finish are the /setup words that are not step IDs: again starts the first run over, and finish ends it.
const (
	again  = "again"
	finish = "finish"
)

// wayWords maps each way through the first run to its title and its description.
var wayWords = map[string][2]string{
	firstrun.Quick:  {"Quick", "Set your language and model, then finish configuring enabled features"},
	firstrun.Full:   {"Full", "Review every setup step, including completed steps"},
	firstrun.Blank:  {"Blank", "Set up the essentials and disable optional features"},
	firstrun.Import: {"Import", "Set up the essentials and import settings from another agent"},
}

type screens struct {
	host *app.App
}

// Register registers the first run: the steps from every feature on one screen, /setup, which opens automatically at app start while
// the first run is due.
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
		Short:   "Set up icebath",
		Slash:   []string{"setup"},
		Usage:   "[step|" + strings.Join(firstrun.Ways, "|") + "|" + again + "|" + finish + "]",
		Actions: stepKeys,
		Where:   map[string]string{stepsContext: "setup steps"},
		Open:    f.show,
		Follows: map[string]func(*tui.Kit, string) tea.Cmd{
			setupconfig.Open: func(_ *tui.Kit, value string) tea.Cmd {
				f.open = app.On(value)
				return nil
			},
			// When the window opens or switches to another profile, the profile first run opens automatically while it is due
			profileconfig.Active: func(kit *tui.Kit, _ string) tea.Cmd { return f.due(kit) },
		},
	}}
}

// proof is the result of a step try while the screen was open.
type proof struct {
	worked bool
	said   string
}

// row is one screen row: the chosen way, or a step.
type row struct {
	way  bool
	step firstrun.Row
}

// firstRun is the first run for the window profile on the screen.
type firstRun struct {
	host     *app.App
	service  setupv1connect.SetupServiceClient
	settings configv1connect.ConfigServiceClient
	// open mirrors the Automatic setup setting
	open bool
	kit  *tui.Kit
	hub  *cards.Hub
	list *cards.List
	// steps lists the last read steps: the server steps, then here, the steps that this window and its computer add. plan is the plan
	// made from steps and progress.
	steps, here []firstrun.Step
	progress    firstrun.Progress
	plan        firstrun.Plan
	loaded      bool
	err         error
	shown       []row
	// away is the step with its page open over the screen. The step is marked as gone through when the user comes back. It is empty
	// while no step page is open.
	away string
	// proofs maps step IDs to the step try results since the window opened
	proofs map[string]proof
}

// fetch reads the profile and computer steps and the progress off the UI loop. It returns every step, the window steps and the
// progress.
func (f *firstRun) fetch(kit *tui.Kit) ([]firstrun.Step, []firstrun.Step, firstrun.Progress, error) {
	response, err := f.service.Plan(kit.Env.Ctx, &setupv1.PlanRequest{})
	if err != nil {
		return nil, nil, firstrun.Progress{}, err
	}
	here := f.host.Steps(kit)
	return append(stepsOf(response.GetSteps()), here...), here, progressOf(response.GetProgress()), nil
}

// due opens the first needed step page while the Automatic setup setting is on and the first run is not finished.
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

// alone opens a needed step page on its own over the first window, without the steps list.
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

// show opens the screen for the argument: the current step when the argument is empty, a step ID with that step page opened over the
// screen, a way, again to start the first run over, or finish to end it.
func (f *firstRun) show(kit *tui.Kit, argument string) tea.Cmd {
	f.kit = kit
	word := strings.ToLower(strings.TrimSpace(argument))
	if word == finish {
		return tui.Async(func() func() tea.Cmd {
			_, err := f.service.Mark(context.WithoutCancel(kit.Env.Ctx), &setupv1.MarkRequest{Mark: setup.MarkFinish})
			return func() tea.Cmd {
				if err != nil {
					return kit.WM.Toast(lang.Reason(err), wm.Warn, wm.DefaultToastTTL)
				}
				return kit.WM.Toast("Setup is complete, and /setup reopens it.", wm.Success, wm.DefaultToastTTL)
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

// find returns the read step with the given ID, or false when no present step has that ID.
func (f *firstRun) find(id string) (firstrun.Step, bool) {
	at := slices.IndexFunc(f.steps, func(step firstrun.Step) bool { return step.ID == id && !step.Found.Absent })
	if at < 0 {
		return firstrun.Step{}, false
	}
	return f.steps[at], true
}

// build shows the steps list on its own hub. The list stays beneath a step page opened over it and comes back when that page closes.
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
		// The intro is static and whether setup is complete sits in the frame's trailer, so no row moves when the plan changes
		Intro: func() []string {
			return []string{"Each step opens a settings page. Nothing is sent until you make a choice there."}
		},
		Status: f.status,
		Rows:   f.rows,
		Detail: f.detail,
		Facts:  f.facts,
		Empty:  func() string { return tui.Waiting(f.loaded, f.err, "No setup steps yet.") },
		Hints:  f.hints,
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"setup.open":   f.use,
			"setup.skip":   f.skip,
			"setup.try":    f.tryRow,
			"setup.next":   func(*cards.List, int) tea.Cmd { return f.next() },
			"setup.finish": func(*cards.List, int) tea.Cmd { return f.end() },
		},
		Free: map[string]bool{"setup.next": true, "setup.finish": true},
		// When the user comes back from a step page, the list marks that step as gone through and puts the cursor on the current step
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
		return kit.WM.Toast("Saved your setup progress, and /setup continues it.", wm.Info, wm.DefaultToastTTL)
	})
	return cmd
}

// read reads the steps and the progress again, then calls then on the UI loop.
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
				if f.hub != nil {
					return f.hub.Fail(lang.Reason(err))
				}
				return wm.Notify(lang.Reason(err), wm.Error)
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

// made builds the plan from the read steps and progress, and the rows that show the plan.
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

// mark records the user action, then calls then with the updated plan. When the chosen way has no waiting step left after the action,
// the first run is finished and no longer opens automatically.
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

// ended finishes a first run with no waiting step left and tells the user that setup is complete.
func (f *firstRun) ended() tea.Cmd {
	return tea.Batch(f.mark(setup.MarkFinish, "", nil),
		f.hub.Done("Setup is complete, and /setup reopens it."))
}

// current puts the cursor on the current step.
func (f *firstRun) current() tea.Cmd {
	if at := slices.IndexFunc(f.shown, func(r row) bool { return !r.way && r.step.Step.ID == f.plan.Current }); at >= 0 {
		f.list.Select(at)
	}
	return nil
}

// wayChosen puts the cursor on the current step after the user picks a way. Blank also opens the blank slate page, and Import opens the
// step page for importing the setup from another agent.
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

// status returns the frame's trailer: whether setup is complete.
func (f *firstRun) status() string {
	if f.plan.Finished {
		return "Complete"
	}
	return ""
}

// rows returns the row cells: the chosen way first, then each step with its mark, its state and the step findings.
func (f *firstRun) rows() [][]string {
	t := f.kit.Env.Theme
	cells := make([][]string, len(f.shown))
	for i, r := range f.shown {
		if r.way {
			words := wayWords[f.plan.Way]
			cells[i] = []string{"", "Mode", words[0], render.Dim(words[1], t)}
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

// markOf returns the mark before a step: current, set up, skipped or waiting.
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

// standing returns the step state in words.
func standing(r firstrun.Row) string {
	said := map[firstrun.State]string{firstrun.Done: "Configured", firstrun.Gone: "Reviewed", firstrun.Skipped: "Skipped",
		firstrun.Due: "To do"}[r.State]
	switch {
	case r.State == firstrun.Due && r.Step.Needed:
		said = "Needed"
	case r.State == firstrun.Due && r.Step.Found.Lacks:
		said = "Incomplete"
	}
	switch {
	case r.Proved:
		said += ", verified"
	case r.Step.Proves && (r.State == firstrun.Done || r.State == firstrun.Gone):
		said += ", untested"
	}
	return said
}

// detail returns the lines about the selected row: what the step is for, what was found, and what a try found.
func (f *firstRun) detail(i int) []string {
	if i < 0 || i >= len(f.shown) {
		return nil
	}
	if f.shown[i].way {
		return []string{wayWords[f.plan.Way][1] + "."}
	}
	step := f.shown[i].step.Step
	lines := []string{step.About}
	if step.Found.Said != "" {
		lines = append(lines, step.Found.Said)
	}
	if tried, ok := f.proofs[step.ID]; ok {
		lines = append(lines, tried.said)
	}
	return lines
}

// facts returns the selected step's labeled values: what this computer has that the step can use.
func (f *firstRun) facts(i int) []render.Fact {
	if i < 0 || i >= len(f.shown) || f.shown[i].way {
		return nil
	}
	offers := f.shown[i].step.Step.Found.Offers
	if len(offers) == 0 {
		return nil
	}
	return []render.Fact{{Label: "Detected", Value: strs.Capital(strs.And(offers))}}
}

// hints returns the buttons for the selected row.
func (f *firstRun) hints(_ *cards.List, i int) []wm.Hint {
	if i < 0 || i >= len(f.shown) {
		return []wm.Hint{{Action: "setup.next"}, {Action: "setup.finish"}}
	}
	if f.shown[i].way {
		return []wm.Hint{{Action: "setup.open", Label: "change"}, {Action: "setup.next"}, {Action: "setup.finish"}}
	}
	r := f.shown[i].step
	hints := []wm.Hint{{Action: "setup.open", Label: "open"}}
	switch r.State {
	case firstrun.Skipped:
		hints = append(hints, wm.Hint{Action: "setup.skip", Label: "restore"})
	case firstrun.Due:
		hints = append(hints, wm.Hint{Action: "setup.skip", Label: "skip"})
	}
	if r.Step.Proves {
		hints = append(hints, wm.Hint{Action: "setup.try", Label: "test"})
	}
	return append(hints, wm.Hint{Action: "setup.next"}, wm.Hint{Action: "setup.finish"})
}

// use handles Enter on a row: it picks the way again, or opens the step page over the screen.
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
	return f.kit.PickFrom(f.hub, "Mode", []string{"Choose a setup mode. All steps remain available."}, "choose",
		choices, f.plan.Way, func(choice tui.Choice) tea.Cmd {
			return f.mark(setup.MarkWay, choice.ID, func() tea.Cmd { return f.wayChosen(choice.ID) })
		})
}

// openStep makes the step current and opens its page over the screen: the step setting control, the step area in the settings menu,
// the step screen through its slash line, or the blank slate, which this screen shows.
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
			return tea.Batch(view, f.hub.Fail(step.Title+" has no page in this window. Type "+step.Slash+" in a window with that page."))
		}
		page = cmd
	default:
		return tea.Batch(view, f.hub.Fail(step.Title+" has no page to open."))
	}
	f.away = step.ID
	return tea.Batch(view, page)
}

// back returns focus to the current step after the user leaves a step page, without sending any other request.
func (f *firstRun) back(_ string) tea.Cmd {
	return f.current()
}

// skip skips the selected step when it is due, or restores a skipped step, then updates the view.
func (f *firstRun) skip(_ *cards.List, i int) tea.Cmd {
	if i < 0 || i >= len(f.shown) || f.shown[i].way {
		return nil
	}
	r := f.shown[i].step
	if r.State == firstrun.Skipped {
		return f.mark(setup.MarkUnskip, r.Step.ID, nil)
	}
	if r.State == firstrun.Done || r.State == firstrun.Gone {
		return nil
	}
	return f.mark(setup.MarkSkip, r.Step.ID, f.current)
}

// tryRow tries the selected step when the step can prove itself.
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

// try runs the step check, for example a one-word request to the model, and reports the result. A step counts as working only after
// its try worked.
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

// next puts the cursor on the next waiting step after the selected step.
func (f *firstRun) next() tea.Cmd {
	from := ""
	if i := f.list.Index(); i >= 0 && i < len(f.shown) && !f.shown[i].way {
		from = f.shown[i].step.Step.ID
	}
	id := f.plan.Next(from)
	if id == "" {
		return f.hub.Done("All steps are complete.")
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
			f.kit.WM.Toast("Setup is complete, and /setup reopens it.", wm.Success, wm.DefaultToastTTL))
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
			return []string{"Disable optional features. You can enable them later in their settings."}
		},
		Rows: func() [][]string {
			rows := [][]string{{"", "Disable", ""}}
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
				return []wm.Hint{{Action: "hub.use", Label: "disable"}}
			}
			return []wm.Hint{}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i != 0 {
					return nil
				}
				f.hub.Busy("Disabling...")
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
			if err != nil {
				return f.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	}))
}

// stepsOf converts the service steps to first run steps.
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

// progressOf converts the service progress to first run progress.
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
