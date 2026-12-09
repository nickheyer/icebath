package tui

import (
	"cmp"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// FlowContext is the keymap context for job step keys.
const FlowContext = "flow"

// registerFlowKeys registers the job step keys with the app's keymap.
func registerFlowKeys(km *keys.Map) error {
	if keys.ContextDocs[FlowContext] == "" {
		if err := keys.AddContext(FlowContext, "job steps"); err != nil {
			return err
		}
	}
	km.Register(keys.Action{ID: "flow.next", Context: FlowContext, Label: "next", Doc: "Continue to the next step", Default: []string{"ctrl+s"}})
	return nil
}

// Flow is a job in steps, each step one question: a form of typed fields, a list to pick from or a list to mark, with one line that says
// what is asked. The steps are one view on the hub, titled as the job through every step. Esc goes back a step with the answers kept, and
// from the first step it leaves the job.
type Flow struct {
	kit   *Kit
	hub   *cards.Hub
	title string
	steps *cards.Steps
	// asked has the step last shown at each place, and its answers come back when the user returns to that place
	asked []wm.Card
	// chosen has the choice made at each place that showed a list to pick from, and marked has the choices marked at each place that
	// showed a list to mark
	chosen map[int]string
	marked map[int][]string
	// alone reports whether the job is a standalone dialog, and shown whether that dialog is up
	alone, shown bool
	// fills reports whether the job replaces the hub's first view, so the first step is the hub's first view
	fills bool
}

// Flow starts a job in steps over the hub, titled as the job. Its first question shows it.
func (k *Kit) Flow(hub *cards.Hub, title string) *Flow {
	return &Flow{kit: k, hub: hub, title: title, chosen: map[int]string{}, marked: map[int][]string{}}
}

// FlowAlone starts a job in steps in a standalone dialog, titled as the job. Its first question shows the dialog.
func (k *Kit) FlowAlone(title string) *Flow {
	steps := cards.NewSteps(title)
	return &Flow{kit: k, hub: k.Hub("flow:"+title, steps), title: title, steps: steps, chosen: map[int]string{}, marked: map[int][]string{},
		alone: true}
}

// FlowIn starts a job in steps that fills the hub, titled as the job. Its first question replaces the hub's first view, such as a view that
// shows while the first question's content loads, and esc from the first question closes the hub's dialog.
func (k *Kit) FlowIn(hub *cards.Hub, title string) *Flow {
	return &Flow{kit: k, hub: hub, title: title, chosen: map[int]string{}, marked: map[int][]string{}, fills: true}
}

// Hub returns the job's hub, which shows the work in flight in its foot.
func (f *Flow) Hub() *cards.Hub { return f.hub }

// Step returns the visible step. It is nil before the first step shows and after the job left the hub. A caller that reads something
// before it shows the next step keeps the visible step, and drops what it read when the user moved to another step in the meantime.
func (f *Flow) Step() wm.Card {
	if f.steps == nil || !f.hub.Holds(f.steps) {
		return nil
	}
	return f.steps.Step()
}

// at returns the next step's place.
func (f *Flow) at() int {
	if f.steps == nil || !f.hub.Holds(f.steps) {
		return 0
	}
	return f.steps.Len()
}

// Ask asks the next question in a form of fields under the intro, with verb on the button that enter presses from the last field, and Next
// when verb is empty. Every step says what is asked once: above its fields, or in the form's help pane for a single-field step, before the
// field's own help. Fields asked at this place before come back as they were left. A choice field with a long list opens it over the hub.
// The intro shows as plain words, since a step words it from what a service said as often as from its own text.
func (f *Flow) Ask(intro string, fields []cards.Field, verb string, next func(values map[string]string) tea.Cmd) tea.Cmd {
	at := f.at()
	intro = term.StripToolMetadata(term.SanitizeDisplay(intro))
	fields = slices.Clone(fields)
	if len(fields) == 1 {
		if help := fields[0].Help; intro != "" && intro != help {
			fields[0].Help = strings.TrimSpace(intro + "\n" + help)
		}
		intro = ""
	}
	if old, ok := f.before(at).(*cards.Form); ok {
		was := old.Values()
		for i := range fields {
			if value, kept := was[fields[i].ID]; kept {
				fields[i].Value = value
			}
		}
	}
	form := cards.NewForm(f.kit.Env, cards.FormSpec{
		Title:  f.title,
		Intro:  lines(intro),
		Fields: fields,
		Submit: cmp.Or(verb, lang.T("Next")),
		Done:   func(_ *cards.Form, values map[string]string) tea.Cmd { return next(values) },
		Pick:   func(form *cards.Form, field cards.Field) tea.Cmd { return f.kit.PickField(f.hub, form, field) },
	})
	return f.show(at, form)
}

// Pick asks the next question as a list to pick from under the intro, with the current choice marked. A choice made at this place before
// is selected again.
func (f *Flow) Pick(intro string, choices []Choice, current string, next func(choice Choice) tea.Cmd) tea.Cmd {
	return f.PickVerb(intro, choices, current, "", next)
}

// PickVerb is Pick with verb on the button, such as Add for a choice that ends the job. An empty verb shows Choose.
func (f *Flow) PickVerb(intro string, choices []Choice, current, verb string, next func(choice Choice) tea.Cmd) tea.Cmd {
	at := f.at()
	held := current
	if _, ok := f.before(at).(*cards.List); ok && f.chosen[at] != "" {
		held = f.chosen[at]
	}
	list := f.kit.choices(f.title, lines(intro), cmp.Or(strings.ToLower(verb), lang.T("choose")), choices, current, func(choice Choice) tea.Cmd {
		f.chosen[at] = choice.ID
		return next(choice)
	})
	for i, choice := range choices {
		if choice.ID == held {
			list.Select(i)
		}
	}
	return f.show(at, list)
}

// Mark asks the next question as a list of choices to mark under the intro, any number of them, with the choices in marked marked at
// first. Enter or a click on the selected choice marks or unmarks it, and the button labeled verb, Next when verb is empty, passes the
// marked choices' IDs to next in the choices' order. A choice with Every set stands for all the other choices: marking it marks them all,
// unmarking it unmarks them all, and it shows marked while they all are. The marks made at this place before come back.
func (f *Flow) Mark(intro string, choices []Choice, marked []string, verb string, next func(marked []string) tea.Cmd) tea.Cmd {
	at := f.at()
	if _, ok := f.before(at).(*cards.List); ok {
		if held, kept := f.marked[at]; kept {
			marked = held
		}
	}
	list := f.kit.marks(f.title, lines(intro), cmp.Or(verb, lang.T("Next")), choices, marked, func(now []string) { f.marked[at] = now }, next)
	return f.show(at, list)
}

// Show shows the caller's own view as the next step, such as a sign-in page. Esc goes back a step from it like from any other step.
func (f *Flow) Show(view wm.Card) tea.Cmd { return f.show(f.at(), view) }

// Job runs a job on a job page over the steps, like Kit.Job, as the job's last step. While the job wrote nothing and did not end well, esc
// from the page goes back to the step under it, and a job that fails before it wrote anything closes its page, so the step under it shows
// again with the failure in a toast and the answers can change. Once the job wrote output or ended well, the answers are spent, and the
// page's closing ends the job's steps too. For a job that fills its dialog, the dialog closes with them.
func (f *Flow) Job(title string, run func(out Output) Outcome, ended func() tea.Cmd) tea.Cmd {
	var j *job
	j = f.kit.job(f.hub, title, run, func() tea.Cmd {
		var cmds []tea.Cmd
		if ended != nil {
			cmds = append(cmds, ended())
		}
		if !j.began() && !j.closed {
			cmds = append(cmds, f.hub.Close(j.page))
		}
		return tea.Batch(cmds...)
	})
	j.closes = f.alone || f.fills
	j.left = func() tea.Cmd {
		// A hub that leaves the screen closes every view on it, and nothing more is closed for it
		if !f.hub.Shown() || !j.began() {
			return nil
		}
		return f.End()
	}
	return f.hub.Push(j.page)
}

// End ends the job: the flow closes, and so does a menu that the user opened directly for this job.
func (f *Flow) End() tea.Cmd {
	if f.steps == nil || !f.hub.Holds(f.steps) {
		return nil
	}
	return f.hub.Finish(f.steps)
}

// before returns the step last shown at the place. It is nil when no step showed there.
func (f *Flow) before(at int) wm.Card {
	if at < len(f.asked) {
		return f.asked[at]
	}
	return nil
}

// show shows the step at its place: the first step puts the job on the hub, over the views there or in place of them for a job that fills
// the hub, and each later step follows the visible step.
func (f *Flow) show(at int, step wm.Card) tea.Cmd {
	f.asked = append(f.asked[:min(at, len(f.asked))], step)
	if f.alone {
		if !f.shown {
			f.shown = true
			return tea.Batch(f.kit.WM.ShowOverlay(f.hub), f.steps.Next(step))
		}
		return f.steps.Next(step)
	}
	if at == 0 {
		f.steps = cards.NewSteps(f.title)
		if f.fills {
			return tea.Batch(f.hub.PopTo(f.hub.Root()), f.hub.Swap(f.steps), f.steps.Next(step))
		}
		return tea.Batch(f.hub.Push(f.steps), f.steps.Next(step))
	}
	return f.steps.Next(step)
}

// marks returns a list of choices to mark, built on the pick list's own list (choiceList): typing filters it, each choice shows its title
// after the kit's mark, and the selected choice's detail shows in the detail pane. Enter or a click on the selected choice turns its mark,
// and kept receives the marked choices' IDs after every turn. The button labeled verb passes them to next, also while the filter hides
// every choice.
func (k *Kit) marks(title string, intro []string, verb string, choices []Choice, marked []string, kept func(marked []string),
	next func(marked []string) tea.Cmd) *cards.List {
	every := slices.ContainsFunc(choices, func(choice Choice) bool { return choice.Every && slices.Contains(marked, choice.ID) })
	on := map[string]bool{}
	for _, choice := range choices {
		if !choice.Every && (every || slices.Contains(marked, choice.ID)) {
			on[choice.ID] = true
		}
	}
	// all reports whether every choice that stands for itself is marked, and there is at least one
	all := func() bool {
		some := false
		for _, choice := range choices {
			if !choice.Every {
				if !on[choice.ID] {
					return false
				}
				some = true
			}
		}
		return some
	}
	shows := func(choice Choice) bool {
		if choice.Every {
			return all()
		}
		return on[choice.ID]
	}
	picked := func() []string {
		var out []string
		for _, choice := range choices {
			if shows(choice) {
				out = append(out, choice.ID)
			}
		}
		return out
	}
	// The rows are made again only after a turn or in another style, and are otherwise returned as the same slice, which the list reads as
	// unchanged rows
	var rows [][]string
	var look theme.ID
	turned := true
	// The buttons never change: turning the selected choice's mark and continuing, or only continuing while the filter hides every choice
	onward := []wm.Hint{{Action: "flow.next", Label: verb}}
	turning := []wm.Hint{{Action: "hub.use", Label: lang.T("change")}, onward[0]}
	var list *cards.List
	list = k.choiceList(intro, choices, cards.ListSpec{
		Title:  title,
		Key:    "marks:" + title,
		Shared: []string{FlowContext},
		Rows: func() [][]string {
			if !turned && rows != nil && look == k.Env.Theme.ID() {
				return rows
			}
			turned, look, rows = false, k.Env.Theme.ID(), make([][]string, len(choices))
			for i, choice := range choices {
				rows[i] = []string{k.Mark(true, shows(choice)), choice.Title}
			}
			return rows
		},
		Free: map[string]bool{"flow.next": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 {
				return onward
			}
			return turning
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if choice := choices[i]; choice.Every {
					now := !all()
					for _, other := range choices {
						if !other.Every {
							on[other.ID] = now
						}
					}
				} else {
					on[choice.ID] = !on[choice.ID]
				}
				turned = true
				list.Refresh()
				kept(picked())
				return nil
			},
			"flow.next": func(*cards.List, int) tea.Cmd { return next(picked()) },
		},
	})
	return list
}

// lines returns the line that says what a step asks, as the lines above the step, and nothing when the line is empty.
func lines(intro string) []string {
	if intro == "" {
		return nil
	}
	return []string{intro}
}
