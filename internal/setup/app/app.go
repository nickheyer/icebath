package app

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	"github.com/nickheyer/icebath/v2/internal/server"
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

// again, finish, and reset are the /setup subcommands that are not step IDs.
const (
	again  = "again"
	finish = "finish"
	reset  = "reset"
)

// watchPause bounds initial reconnect backoff for the setup state watch stream.
const watchPause = time.Second

// wayWords maps each way through the first run to its title and its description.
var wayWords = sync.OnceValue(func() map[string][2]string {
	return map[string][2]string{
		firstrun.Quick:  {"Quick", "Set your language and model, then finish configuring enabled features"},
		firstrun.Full:   {"Full", "Review every setup step, including completed steps"},
		firstrun.Blank:  {"Blank", "Set up the essentials and disable optional features"},
		firstrun.Import: {"Import", "Set up the essentials and import settings from another agent"},
	}
})

type screens struct{}

// Register registers the first run: the steps from every feature on one screen, /setup, which opens automatically at app start while
// the first run is due.
func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	f := &firstRun{
		service:  setupv1connect.NewSetupServiceClient(conn),
		settings: configv1connect.NewConfigServiceClient(conn),
		open:     true,
		proofs:   map[string]proof{},
	}
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupApp,
		Order:   5,
		Title:   "Set up icebath",
		Short:   "Set up icebath",
		Slash:   []string{"setup"},
		Usage:   "[step|" + strings.Join(firstrun.Ways, "|") + "|" + again + "|" + finish + "|" + reset + "]",
		Actions: stepKeys,
		Where:   map[string]string{stepsContext: "setup steps"},
		Open:    f.show,
		Follows: map[string]func(*tui.Kit, string) tea.Cmd{
			setupconfig.Open: func(_ *tui.Kit, value string) tea.Cmd {
				f.open = app.On(value)
				return nil
			},
			// Clear cached proofs and open or refresh setup when switching profiles.
			profileconfig.Active: func(kit *tui.Kit, _ string) tea.Cmd {
				clear(f.proofs)
				f.kit = kit
				if f.hub != nil && kit.WM.ShowsOverlay(f.hub) {
					f.watch(kit)
					return f.read(f.current)
				}
				return f.due(kit)
			},
		},
	}}
}

// proof caches the latest test result for a step while the screen is open.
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
	service  setupv1connect.SetupServiceClient
	settings configv1connect.ConfigServiceClient
	// open mirrors the Automatic setup setting
	open bool
	kit  *tui.Kit
	hub  *cards.Hub
	list *cards.List
	// steps, progress, and plan reflect the latest server-computed setup plan.
	steps    []firstrun.Step
	progress firstrun.Progress
	plan     firstrun.Plan
	// revision is the server's token for the plan on screen, and stopWatch ends the stream that tells when it moves.
	revision  string
	stopWatch context.CancelFunc
	loaded    bool
	err       error
	shown     []row
	// away is the step ID for the page currently open over the setup list.
	away string
	// proofs maps step IDs to verification results recorded while the screen is open.
	proofs map[string]proof
}

// fetch loads the server-computed setup plan and saved progress.
func (f *firstRun) fetch(kit *tui.Kit) (*setupv1.PlanResponse, error) {
	return f.service.Plan(kit.Env.Ctx, &setupv1.PlanRequest{})
}

// applyPlan installs a server-computed PlanResponse and rebuilds the displayed rows.
func (f *firstRun) applyPlan(response *setupv1.PlanResponse) {
	f.loaded, f.err = true, nil
	f.revision = response.GetRevision()
	f.plan, f.progress = firstrun.Read(response)
	f.steps = make([]firstrun.Step, 0, len(f.plan.Rows))
	for _, r := range f.plan.Rows {
		f.steps = append(f.steps, r.Step)
	}
	f.shown = []row{{way: true}}
	for _, step := range f.plan.Shown() {
		f.shown = append(f.shown, row{step: step})
	}
	if f.list != nil {
		f.list.Refresh()
	}
}

// due automatically opens setup when auto-setup is enabled, showing either the single missing required step's
// editor or the full setup list as decided by opening.
func (f *firstRun) due(kit *tui.Kit) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		state, stateErr := f.service.State(kit.Env.Ctx, &setupv1.StateRequest{})
		if stateErr == nil && !state.GetDue() && state.GetReady() {
			return nil
		}
		response, err := f.fetch(kit)
		return func() tea.Cmd {
			if err != nil || !f.open || f.hub != nil && kit.WM.ShowsOverlay(f.hub) {
				return nil
			}
			f.applyPlan(response)
			step, list := opening(f.plan, f.progress, response.GetDue())
			for _, need := range f.plan.Needs {
				if need.ID == step {
					return f.alone(kit, need)
				}
			}
			if list {
				return f.show(kit, "")
			}
			return nil
		}
	})
}

// opening decides what a window opens automatically for profile setup: a single required step's editor (step ID),
// the full setup list (list), or nothing. due reports whether the server considers first-run setup due (for example,
// a fresh OS user who has never configured icebath).
//
// Completed setups with no remaining steps open nothing. Required steps still needing attention exclude those
// skipped during a completed setup (which can still be reopened with /setup). A single missing step opens its
// editor directly unless first-run is due. The full setup list opens when first-run is due and unfinished, or
// when multiple required steps are missing. Required steps that become missing after completion, or were skipped
// in an unfinished run, prompt again.
func opening(plan firstrun.Plan, progress firstrun.Progress, due bool) (step string, list bool) {
	if plan.Finished {
		return "", false
	}
	finished := !progress.Finished.IsZero()
	var needs []string
	for _, need := range plan.Needs {
		if !finished || !slices.Contains(progress.Skipped, need.ID) {
			needs = append(needs, need.ID)
		}
	}
	switch {
	case !due && len(needs) == 1:
		return needs[0], false
	case due && !finished, len(needs) > 0:
		return "", true
	}
	return "", false
}

// alone opens a single required step editor directly over the main window.
func (f *firstRun) alone(kit *tui.Kit, step firstrun.Step) tea.Cmd {
	if step.Setting == "" {
		return f.show(kit, step.ID)
	}
	f.kit = kit
	ctx := context.WithoutCancel(kit.Env.Ctx)
	viewed := tui.Behind(func() func() tea.Cmd {
		f.service.Mark(ctx, &setupv1.MarkRequest{Action: setupv1.MarkAction_MARK_ACTION_VIEW, About: step.ID})
		return nil
	})
	return tea.Batch(viewed, configapp.Alone(kit, f.settings, "", step.Setting))
}

// show opens /setup with optional step, mode, again, finish, or reset argument.
func (f *firstRun) show(kit *tui.Kit, argument string) tea.Cmd {
	f.kit = kit
	word := strings.ToLower(strings.TrimSpace(argument))
	if word == finish {
		return tui.Async(func() func() tea.Cmd {
			_, err := f.service.Mark(context.WithoutCancel(kit.Env.Ctx), &setupv1.MarkRequest{Action: setupv1.MarkAction_MARK_ACTION_FINISH})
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
		return tea.Batch(cmd, f.mark(setupv1.MarkAction_MARK_ACTION_AGAIN, "", f.current))
	case word == reset:
		return tea.Batch(cmd, f.read(func() tea.Cmd {
			f.list.Confirm(cards.Question{
				Text:    "Back up profile settings, restore defaults, and restart setup?",
				Verb:    "Reset",
				Deletes: true,
			}, f.reset)
			return nil
		}))
	case firstrun.Way(word):
		return tea.Batch(cmd, f.mark(setupv1.MarkAction_MARK_ACTION_WAY, word, func() tea.Cmd { return f.wayChosen(word) }))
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
		return f.hub.Fail("Setup step " + word + " does not exist. Available steps: " + strs.And(ids) + ".")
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

// build creates the setup steps hub list.
func (f *firstRun) build(kit *tui.Kit) tea.Cmd {
	if f.hub != nil && kit.WM.ShowsOverlay(f.hub) {
		return kit.WM.ShowOverlay(f.hub)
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
		// Keep intro static and show completion status in the frame footer.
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
		// Mark the visited step completed and refocus the current step when returning.
		OnFocus: func(*cards.List) tea.Cmd {
			id := f.away
			if id == "" {
				return nil
			}
			f.away = ""
			return f.mark(setupv1.MarkAction_MARK_ACTION_GONE, id, func() tea.Cmd { return f.back(id) })
		},
	})
	hub, cmd := kit.Show(Screen, f.list)
	hub.Stick()
	f.hub = hub
	f.watch(kit)
	hub.OnClose(func() tea.Cmd {
		f.unwatch()
		f.hub, f.list, f.away = nil, nil, ""
		if f.plan.Finished || len(f.plan.Left()) == 0 {
			return nil
		}
		return kit.WM.Toast("Saved your setup progress, and /setup continues it.", wm.Info, wm.DefaultToastTTL)
	})
	return cmd
}

// unwatch cancels any active setup state watch stream.
func (f *firstRun) unwatch() {
	if f.stopWatch != nil {
		f.stopWatch()
		f.stopWatch = nil
	}
}

// watch subscribes to SetupService.Watch while the setup hub is open and reloads the plan when the revision changes.
func (f *firstRun) watch(kit *tui.Kit) {
	f.unwatch()
	ctx, cancel := context.WithCancel(kit.Env.Ctx)
	f.stopWatch = cancel
	go func() {
		pause := watchPause
		for ctx.Err() == nil {
			stream, err := f.service.Watch(ctx, &setupv1.WatchRequest{})
			if err == nil {
				for {
					state, recvErr := stream.Receive()
					if recvErr != nil {
						err = recvErr
						break
					}
					pause = watchPause
					rev, ended := state.GetRevision(), state.GetEnded()
					kit.Apply(func() tea.Cmd {
						if ctx.Err() != nil || f.hub == nil || !kit.WM.ShowsOverlay(f.hub) {
							return nil
						}
						if !f.loaded || ended == "" && rev == f.revision {
							return nil
						}
						return f.read(nil)
					})
				}
				stream.Close()
			}
			if ctx.Err() != nil || connect.CodeOf(err) == connect.CodeUnimplemented {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(pause):
			}
			pause = min(2*pause, server.AttendPauseMost)
		}
	}()
}

// call runs a SetupService request off the UI loop and hands its reply to then on the UI loop. The user may close the setup screen
// while the request runs, so a failure shows on the screen when it is still open and as a notice when it is not.
func call[R any](f *firstRun, request func() (R, error), then func(R) tea.Cmd) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		reply, err := request()
		return func() tea.Cmd {
			if err != nil {
				return f.fail(lang.Reason(err))
			}
			return then(reply)
		}
	})
}

// done reports a success on the setup screen while it is open, and as a notice once it closed.
func (f *firstRun) done(text string) tea.Cmd {
	if f.hub == nil {
		return wm.Notify(text, wm.Success)
	}
	return f.hub.Done(text)
}

// fail reports a failure on the setup screen while it is open, and as a notice once it closed.
func (f *firstRun) fail(text string) tea.Cmd {
	if f.hub == nil {
		return wm.Notify(text, wm.Error)
	}
	return f.hub.Fail(text)
}

// read reloads setup steps and progress, then invokes then on the UI loop while the setup screen is still open, since then acts on it.
func (f *firstRun) read(then func() tea.Cmd) tea.Cmd {
	kit := f.kit
	return tui.Async(func() func() tea.Cmd {
		response, err := f.fetch(kit)
		return func() tea.Cmd {
			if err != nil {
				f.loaded, f.err = true, err
				if f.list != nil {
					f.list.Refresh()
				}
				return f.fail(lang.Reason(err))
			}
			f.applyPlan(response)
			if then == nil || f.hub == nil {
				return nil
			}
			return then()
		}
	})
}

// mark records a user action and invokes then with the updated plan, finishing setup automatically if no required steps remain. then
// acts on the setup screen, so it is skipped when the user closed the screen while the action was saved.
func (f *firstRun) mark(action setupv1.MarkAction, about string, then func() tea.Cmd) tea.Cmd {
	ctx := context.WithoutCancel(f.kit.Env.Ctx)
	return call(f, func() (*setupv1.PlanResponse, error) {
		return f.service.Mark(ctx, &setupv1.MarkRequest{Action: action, About: about})
	}, func(response *setupv1.PlanResponse) tea.Cmd {
		if action == setupv1.MarkAction_MARK_ACTION_AGAIN {
			clear(f.proofs)
		}
		f.applyPlan(response)
		var cmds []tea.Cmd
		if action != setupv1.MarkAction_MARK_ACTION_AGAIN && action != setupv1.MarkAction_MARK_ACTION_FINISH && f.plan.Current == "" && !f.plan.Finished {
			cmds = append(cmds, f.ended())
		}
		if then != nil && f.hub != nil {
			cmds = append(cmds, then())
		}
		return tea.Batch(cmds...)
	})
}

// reset backs up profile settings, restores defaults, and restarts setup via SetupService.Reset.
func (f *firstRun) reset() tea.Cmd {
	f.hub.Busy("Resetting settings...")
	ctx := context.WithoutCancel(f.kit.Env.Ctx)
	return call(f, func() (*setupv1.PlanResponse, error) {
		return f.service.Reset(ctx, &setupv1.ResetRequest{})
	}, func(response *setupv1.PlanResponse) tea.Cmd {
		clear(f.proofs)
		f.applyPlan(response)
		said := cmp.Or(response.GetSaid(), "Restored default settings and restarted setup.")
		return tea.Batch(f.done(said), f.current())
	})
}

// ended finishes a first run with no remaining required steps and notifies the user that setup is complete.
func (f *firstRun) ended() tea.Cmd {
	return tea.Batch(f.mark(setupv1.MarkAction_MARK_ACTION_FINISH, "", nil), f.done("Setup is complete, and /setup reopens it."))
}

// current puts the cursor on the current step while the setup screen is open.
func (f *firstRun) current() tea.Cmd {
	if f.list == nil {
		return nil
	}
	if at := slices.IndexFunc(f.shown, func(r row) bool { return !r.way && r.step.Step.ID == f.plan.Current }); at >= 0 {
		f.list.Select(at)
	}
	return nil
}

// wayChosen focuses the current step after mode selection and opens mode-specific pages for Blank or Import.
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
	ways := wayWords()
	for i, r := range f.shown {
		if r.way {
			words := ways[f.plan.Way]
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

// standing formats the human-readable state label for a step row.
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

// detail returns description, findings, and verification lines for the selected row.
func (f *firstRun) detail(i int) []string {
	if i < 0 || i >= len(f.shown) {
		return nil
	}
	if f.shown[i].way {
		return []string{wayWords()[f.plan.Way][1] + "."}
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

// facts returns scope and detected values usable by the selected step.
func (f *firstRun) facts(i int) []render.Fact {
	if i < 0 || i >= len(f.shown) || f.shown[i].way {
		return nil
	}
	step := f.shown[i].step.Step
	var facts []render.Fact
	if step.HostOnly() {
		facts = append(facts, render.Fact{Label: "Scope", Value: "This computer"})
	}
	if offers := step.Found.Offers; len(offers) > 0 {
		facts = append(facts, render.Fact{Label: "Detected", Value: strs.Capital(strs.And(offers))})
	}
	return facts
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

// pickWay opens the setup mode picker.
func (f *firstRun) pickWay() tea.Cmd {
	var choices []tui.Choice
	ways := wayWords()
	for _, way := range firstrun.Ways {
		choices = append(choices, tui.Choice{ID: way, Title: ways[way][0], Detail: ways[way][1]})
	}
	return f.kit.PickFrom(f.hub, "Mode", []string{"Choose a setup mode. All steps remain available."}, "choose",
		choices, f.plan.Way, func(choice tui.Choice) tea.Cmd {
			return f.mark(setupv1.MarkAction_MARK_ACTION_WAY, choice.ID, func() tea.Cmd { return f.wayChosen(choice.ID) })
		})
}

// openStep marks the step viewed and opens its setting, settings area, slash page, or blank-slate page.
func (f *firstRun) openStep(step firstrun.Step) tea.Cmd {
	if f.hub == nil {
		return nil
	}
	view := f.mark(setupv1.MarkAction_MARK_ACTION_VIEW, step.ID, nil)
	if step.ID == setup.Blanked {
		f.away = step.ID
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
			return tea.Batch(view, f.fail(step.Title+" has no page in this window. Run "+step.Slash+" in a window that supports it."))
		}
		page = cmd
	default:
		return tea.Batch(view, f.fail(step.Title+" has no page to open."))
	}
	f.away = step.ID
	return tea.Batch(view, page)
}

// back refocuses the current step when returning from a step page.
func (f *firstRun) back(_ string) tea.Cmd {
	return f.current()
}

// skip toggles skipping a pending step and refreshes the view.
func (f *firstRun) skip(_ *cards.List, i int) tea.Cmd {
	if i < 0 || i >= len(f.shown) || f.shown[i].way {
		return nil
	}
	r := f.shown[i].step
	if r.State == firstrun.Skipped {
		return f.mark(setupv1.MarkAction_MARK_ACTION_UNSKIP, r.Step.ID, nil)
	}
	if r.State == firstrun.Done || r.State == firstrun.Gone {
		return nil
	}
	return f.mark(setupv1.MarkAction_MARK_ACTION_SKIP, r.Step.ID, f.current)
}

// tryRow tests the selected step if it supports verification.
func (f *firstRun) tryRow(_ *cards.List, i int) tea.Cmd {
	if i < 0 || i >= len(f.shown) || f.shown[i].way {
		return nil
	}
	step := f.shown[i].step.Step
	if !step.Proves {
		return f.hub.Fail(step.Title + " has no test to run.")
	}
	return f.try(step)
}

// try runs the step's verification check and displays the result.
func (f *firstRun) try(step firstrun.Step) tea.Cmd {
	f.hub.Busy("Testing " + strs.Lower(step.Title) + "...")
	ctx := context.WithoutCancel(f.kit.Env.Ctx)
	return call(f, func() (*setupv1.ProveResponse, error) {
		return f.service.Prove(ctx, &setupv1.ProveRequest{Step: step.ID})
	}, func(response *setupv1.ProveResponse) tea.Cmd {
		f.proofs[step.ID] = proof{worked: response.GetWorked(), said: response.GetSaid()}
		said := f.done(step.Title + " succeeded. " + response.GetSaid())
		if !response.GetWorked() {
			said = f.fail(step.Title + " failed. " + response.GetSaid())
		}
		return tea.Batch(said, f.read(f.current))
	})
}

// next selects the next incomplete step after the cursor.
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

// end completes setup and dismisses the screen.
func (f *firstRun) end() tea.Cmd {
	return f.mark(setupv1.MarkAction_MARK_ACTION_FINISH, "", func() tea.Cmd {
		return tea.Batch(f.kit.WM.DismissCard(f.hub),
			f.kit.WM.Toast("Setup is complete, and /setup reopens it.", wm.Success, wm.DefaultToastTTL))
	})
}

// blank opens the blank-slate page listing optional features that can be disabled.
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
			if !loaded || failed != nil || len(blanks) == 0 {
				return nil
			}
			now := f.kit.Env.Theme
			rows := [][]string{{"", "Disable", ""}}
			for _, blank := range blanks {
				mark := now.Glyphs.Todo
				if blank.GetAlready() {
					mark = now.Glyphs.Done
				}
				rows = append(rows, []string{mark, blank.GetTitle(), render.Dim(blank.GetSaid(), now)})
			}
			return rows
		},
		Empty: func() string { return tui.Waiting(loaded, failed, "No optional features to disable.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if loaded && failed == nil && len(blanks) > 0 && i == 0 {
				return []wm.Hint{{Action: "hub.use", Label: "disable"}}
			}
			return []wm.Hint{}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if !loaded || failed != nil || len(blanks) == 0 || i != 0 {
					return nil
				}
				f.hub.Busy("Disabling...")
				ctx := context.WithoutCancel(f.kit.Env.Ctx)
				return call(f, func() (*setupv1.BlankResponse, error) {
					return f.service.ApplyBlank(ctx, &setupv1.ApplyBlankRequest{})
				}, func(response *setupv1.BlankResponse) tea.Cmd {
					blanks = response.GetBlanks()
					list.Refresh()
					cmds := []tea.Cmd{f.done(response.GetSaid()), f.read(f.current)}
					if f.hub != nil {
						cmds = append(cmds, f.hub.Close(list))
					}
					return tea.Batch(cmds...)
				})
			},
		},
	})
	ctx := f.kit.Env.Ctx
	return tea.Batch(f.hub.Push(list), tui.AsyncTo(list, func() func() tea.Cmd {
		response, err := f.service.PreviewBlank(ctx, &setupv1.PreviewBlankRequest{})
		return func() tea.Cmd {
			loaded, failed, blanks = true, err, response.GetBlanks()
			list.Refresh()
			if err != nil {
				return f.fail(lang.Reason(err))
			}
			return nil
		}
	}))
}
