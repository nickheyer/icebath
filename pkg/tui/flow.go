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

// Flow presents a multi-step wizard on a hub using forms, pick lists, and multi-select lists, preserving answers when navigating back with Esc.
type Flow struct {
	kit   *Kit
	hub   *cards.Hub
	title string
	steps *cards.Steps
	// asked caches the card shown at each step index so returning restores prior input.
	asked []wm.Card
	// chosen and marked remember selections by step index for single-select and multi-select lists.
	chosen map[int]string
	marked map[int][]string
	// alone indicates a standalone overlay dialog; shown tracks whether it is visible.
	alone, shown bool
	// fills indicates that the first step replaces the hub's initial view.
	fills bool
}

// Flow creates a multi-step flow pushed onto hub.
func (k *Kit) Flow(hub *cards.Hub, title string) *Flow {
	return &Flow{kit: k, hub: hub, title: title, chosen: map[int]string{}, marked: map[int][]string{}}
}

// FlowAlone creates a multi-step flow presented in a standalone overlay hub.
func (k *Kit) FlowAlone(title string) *Flow {
	steps := cards.NewSteps(title)
	return &Flow{kit: k, hub: k.Hub("flow:"+title, steps), title: title, steps: steps, chosen: map[int]string{}, marked: map[int][]string{},
		alone: true}
}

// FlowIn creates a multi-step flow whose first step replaces the hub's root view.
func (k *Kit) FlowIn(hub *cards.Hub, title string) *Flow {
	return &Flow{kit: k, hub: hub, title: title, chosen: map[int]string{}, marked: map[int][]string{}, fills: true}
}

// Hub returns the flow's hub.
func (f *Flow) Hub() *cards.Hub { return f.hub }

// Step returns the active step card, or nil if the flow has not started or has already closed.
func (f *Flow) Step() wm.Card {
	if f.steps == nil || !f.hub.Holds(f.steps) {
		return nil
	}
	return f.steps.Step()
}

// at returns the index for the next step.
func (f *Flow) at() int {
	if f.steps == nil || !f.hub.Holds(f.steps) {
		return 0
	}
	return f.steps.Len()
}

// Ask pushes a form step with intro text, fields, and a submit button label (defaulting to Next).
// Single-field forms fold intro into the field's Help text; revisiting a step restores previous field values.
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

// Pick pushes a single-choice list step, pre-selecting current or the previously chosen item.
func (f *Flow) Pick(intro string, choices []Choice, current string, next func(choice Choice) tea.Cmd) tea.Cmd {
	return f.PickVerb(intro, choices, current, "", next)
}

// PickVerb pushes a single-choice list step with a custom action label (defaulting to choose).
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

// Mark pushes a multi-select list step with intro text, pre-marked IDs, and a submit label (defaulting to Next).
// Choices with Every toggle all other choices together; revisiting a step restores prior marks.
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

// Show pushes a custom card as the next step in the flow.
func (f *Flow) Show(view wm.Card) tea.Cmd { return f.show(f.at(), view) }

// Job runs a background job page as the final flow step.
// If the job fails before producing output or completing, its page closes so the user can revise earlier steps; otherwise closing it ends the flow.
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
		// Skip ending the flow if the hub has already been dismissed.
		if !f.hub.Shown() || !j.began() {
			return nil
		}
		return f.End()
	}
	return f.hub.Push(j.page)
}

// End closes the flow and dismisses its overlay if applicable.
func (f *Flow) End() tea.Cmd {
	if f.steps == nil || !f.hub.Holds(f.steps) {
		return nil
	}
	return f.hub.Finish(f.steps)
}

// before returns the cached card at step index at, or nil.
func (f *Flow) before(at int) wm.Card {
	if at < len(f.asked) {
		return f.asked[at]
	}
	return nil
}

// show records step at index at and pushes or displays it on the hub.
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

// marks builds a filterable multi-select list card for choices.
func (k *Kit) marks(title string, intro []string, verb string, choices []Choice, marked []string, kept func(marked []string),
	next func(marked []string) tea.Cmd) *cards.List {
	every := slices.ContainsFunc(choices, func(choice Choice) bool { return choice.Every && slices.Contains(marked, choice.ID) })
	on := map[string]bool{}
	for _, choice := range choices {
		if !choice.Every && (every || slices.Contains(marked, choice.ID)) {
			on[choice.ID] = true
		}
	}
	// all reports whether at least one non-Every choice exists and all of them are marked.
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
	// Rebuild rows only when marks toggle or the theme changes so unchanged slices skip re-layout.
	var rows [][]string
	var look theme.ID
	turned := true
	// Hints always offer toggling the focused choice (when any match) and continuing to the next step.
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

// lines wraps a non-empty intro string as a single-element slice.
func lines(intro string) []string {
	if intro == "" {
		return nil
	}
	return []string{intro}
}
