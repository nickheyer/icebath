package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Word of /skills that opens the writes waiting for approval
const heldArg = "pending"

// Who asked for a held write, as a person reads it
func whoAsked(name string) string {
	switch name {
	case "background_review":
		return "A review"
	case "curator":
		return "The curator"
	}
	return "The agent"
}

// Lines of what a held write would change, at the width: the operations of a batch as headings, what each adds and takes out in color
func heldLines(w *skillsv1.Waiting, width int, t theme.Theme) []string {
	where := ""
	if w.GetSource() != "" {
		where = " in " + w.GetSource()
	}
	said := []string{render.Heading(w.GetSummary(), t),
		render.Dim(whoAsked(w.GetOrigin())+" asked"+where+", "+render.Relative(w.GetCreated().AsTime())+". "+w.GetReason(), t)}
	if w.GetRevised() {
		said = append(said, render.Warm("You changed it since.", t))
	}
	said = append(said, "")
	for _, line := range strings.Split(strings.TrimRight(w.GetDiff(), "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "Operation "):
			said = append(said, "", render.Heading(line, t))
		case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"):
			said = append(said, render.Dim(line, t))
		case strings.HasPrefix(line, "@@"):
			said = append(said, render.Dim(hunkStart(line), t))
		case strings.HasPrefix(line, "+"):
			said = append(said, render.Good(line, t))
		case strings.HasPrefix(line, "-"):
			said = append(said, render.Bad(line, t))
		default:
			said = append(said, line)
		}
	}
	var lines []string
	for _, line := range said {
		lines = append(lines, strings.Split(render.Wrap(line, width), "\n")...)
	}
	return lines
}

// The writes of skills held for approval because nobody could give it where they were made: each read with what it would change, approved
// (with those to the same skill held before it), changed then approved, or refused
func (s *screen) heldPage() tea.Cmd {
	t := s.kit.Env.Theme
	var held []*skillsv1.Waiting
	var approval, loaded bool
	var failed error
	var list *cards.List
	var load func() tea.Cmd
	load = func() tea.Cmd {
		request := &skillsv1.WaitingRequest{Scope: s.scope()}
		return tui.AsyncTo(list, func() func() tea.Cmd {
			response, err := s.service.Waiting(s.kit.Env.Ctx, request)
			return func() tea.Cmd {
				loaded, failed = true, err
				if err == nil {
					held, approval = response.GetWrites(), response.GetApproval()
				}
				return nil
			}
		})
	}
	// Answers the write and reads them all again, as approving one may apply or refuse others with it
	answer := func(w *skillsv1.Waiting, approve bool) tea.Cmd {
		busy := "Refusing..."
		if approve {
			busy = "Applying..."
		}
		s.hub.Busy(busy)
		request := &skillsv1.AnswerRequest{Scope: s.scope(), Id: w.GetId(), Approve: approve}
		return tui.Call(s.hub, func() (*skillsv1.AnswerResponse, error) {
			return s.service.Answer(s.kit.Env.Ctx, request)
		}, func(response *skillsv1.AnswerResponse) tea.Cmd {
			return tea.Batch(s.hub.Done(response.GetMessage()), load(), s.reload())
		})
	}
	// Opens the operations in the person's editor, saves what they changed, then asks whether to apply it now
	change := func(w *skillsv1.Waiting) tea.Cmd {
		return tui.EditText(s.kit.Env.Ctx, "change-"+w.GetId()+".json", w.GetOperations(), func(edited string, err error) tea.Cmd {
			switch {
			case err != nil:
				return s.hub.Fail(tui.Reason(err))
			case strings.TrimSpace(edited) == strings.TrimSpace(w.GetOperations()):
				return s.hub.Done("Nothing changed.")
			}
			s.hub.Busy("Saving...")
			request := &skillsv1.ReviseRequest{Scope: s.scope(), Id: w.GetId(), Operations: edited}
			return tui.Call(s.hub, func() (*skillsv1.ReviseResponse, error) {
				return s.service.Revise(s.kit.Env.Ctx, request)
			}, func(response *skillsv1.ReviseResponse) tea.Cmd {
				s.hub.Quiet()
				changed := response.GetWrite()
				list.Confirm(cards.Question{Text: "Apply it as you changed it now? " + changed.GetSummary(), Verb: "Apply"},
					func() tea.Cmd { return answer(changed, true) })
				return load()
			})
		})
	}
	list = cards.NewList(s.kit.Env, cards.ListSpec{
		Title:   "Waiting for approval",
		Glyph:   t.Glyphs.Approval,
		Key:     Screen + ":" + heldArg,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			lines := []string{"Changes to skills made where nobody could approve them, such as in a scheduled job or a review. Each waits " +
				"here until you approve, change or refuse it."}
			if loaded && failed == nil && !approval {
				lines = append(lines, render.Dim("Changes are made without asking now (Approval is off). Those held before wait for you.", t))
			}
			return lines
		},
		Columns: []render.Column{{}, {Max: 30}, {Flex: 1}},
		Rows: func() [][]string {
			rows := make([][]string, len(held))
			for i, w := range held {
				rows[i] = []string{render.Relative(w.GetCreated().AsTime()), strings.Join(w.GetSkills(), ", "), w.GetSummary()}
			}
			return rows
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(held) {
				return nil
			}
			return heldLines(held[i], 100, s.kit.Env.Theme)
		},
		Empty: func() string {
			return tui.Waiting(loaded, failed, "No change to skills waits for your approval.")
		},
		Free: map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(held) {
				return []wm.Hint{}
			}
			return []wm.Hint{{Action: "hub.use", Label: "approve"}, {Action: "hub.edit", Label: "change"}, {Action: "hub.remove", Label: "refuse"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				w := held[i]
				l.Confirm(cards.Question{Text: "Apply " + w.GetSummary() + "? Changes to the same skill held before it are applied first.",
					Verb: "Apply"}, func() tea.Cmd { return answer(w, true) })
				return nil
			},
			"hub.edit": func(_ *cards.List, i int) tea.Cmd { return change(held[i]) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				w := held[i]
				l.Confirm(cards.Question{Text: "Refuse " + w.GetSummary() + "? Nothing of it is written.", Verb: "Refuse", Deletes: true},
					func() tea.Cmd { return answer(w, false) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return load() },
		},
	})
	list.ToggleDetail()
	return tea.Batch(s.hub.Push(list), load())
}
