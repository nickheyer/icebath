package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// The /skills word that opens the writes waiting for approval
const heldArg = "pending"

// Who asked for a held write, worded for the user
func whoAsked(name string) string {
	switch name {
	case "background_review":
		return "A review"
	case "curator":
		return "The curator"
	}
	return "The agent"
}

// heldLines returns a held write's detail: who asked and why, then each operation in a batch as a block under its heading. Added and
// removed lines are colored, and tabs are expanded. The detail pane wraps them to its width. The agent wrote the summary, the reason and
// the skill text the diff quotes, so each is made safe to draw first, and a carriage return in the diff breaks the line
func heldLines(w *skillsv1.Waiting, t theme.Theme) []string {
	where := ""
	if source := plain(w.GetSource()); source != "" {
		where = " in " + source
	}
	head := []string{render.Heading(plain(w.GetSummary()), t),
		render.Dim(whoAsked(w.GetOrigin())+" asked"+where+", "+strs.Relative(w.GetCreated().AsTime())+". "+drawable(w.GetReason()), t)}
	if w.GetRevised() {
		head = append(head, render.Warm("You changed it since.", t))
	}
	blocks, part := [][]string{head}, []string(nil)
	for _, line := range strings.Split(strings.TrimRight(drawable(w.GetDiff()), "\n"), "\n") {
		line = render.Untab(line)
		switch {
		case strings.HasPrefix(line, "Operation "):
			blocks, part = append(blocks, part), []string{render.Heading(line, t)}
		case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"):
			part = append(part, render.Dim(line, t))
		case strings.HasPrefix(line, "@@"):
			part = append(part, render.Dim(hunkStart(line), t))
		case strings.HasPrefix(line, "+"):
			part = append(part, render.Good(line, t))
		case strings.HasPrefix(line, "-"):
			part = append(part, render.Bad(line, t))
		default:
			part = append(part, line)
		}
	}
	return render.Blocks(append(blocks, part)...)
}

// heldRow returns a held write's row: when it was asked for, the skills it writes and what it does, safe to draw
func heldRow(w *skillsv1.Waiting) []string {
	return []string{strs.Relative(w.GetCreated().AsTime()), plain(strings.Join(w.GetSkills(), ", ")), plain(w.GetSummary())}
}

// applying is the question asked before a held write is applied, with the earlier held writes to the same skill
func applying(w *skillsv1.Waiting) cards.Question {
	return cards.Question{Text: "Apply " + plain(w.GetSummary()) + "? Changes to the same skill held before it are applied first.", Verb: "Apply"}
}

// revised is the question asked once a held write was changed in the editor, before it is applied as changed
func revised(w *skillsv1.Waiting) cards.Question {
	return cards.Question{Text: "Apply it as you changed it now? " + plain(w.GetSummary()), Verb: "Apply"}
}

// refusing is the question asked before a held write is refused
func refusing(w *skillsv1.Waiting) cards.Question {
	return cards.Question{Text: "Refuse " + plain(w.GetSummary()) + "? None of the change is written.", Verb: "Refuse", Deletes: true}
}

// Skill writes held for approval because nobody could approve them where they were made. Each one can be read along with the change it
// would make, approved together with the earlier held writes to the same skill, changed and then approved, or refused
func (s *screen) heldPage() tea.Cmd {
	t := s.kit.Env.Theme
	var held []*skillsv1.Waiting
	var loaded bool
	var failed error
	var list *cards.List
	var load func() tea.Cmd
	load = func() tea.Cmd {
		request := &skillsv1.WaitingRequest{Scope: s.scope()}
		return tui.AsyncTo(list, func() func() tea.Cmd {
			response, err := s.service.Waiting(s.kit.Env.Ctx, request)
			return func() tea.Cmd {
				loaded, failed = true, err
				if err != nil {
					return s.hub.Fail(lang.Reason(err))
				}
				held = response.GetWrites()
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
	// Opens the operations in the user's editor, saves what they changed, then asks whether to apply it now
	change := func(w *skillsv1.Waiting) tea.Cmd {
		return tui.EditText(s.kit.Env.Ctx, "change-"+w.GetId()+".json", w.GetOperations(), func(edited string, err error) tea.Cmd {
			switch {
			case err != nil:
				return s.hub.Fail(lang.Reason(err))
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
				list.Confirm(revised(changed), func() tea.Cmd { return answer(changed, true) })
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
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows: func() [][]string {
			rows := make([][]string, len(held))
			for i, w := range held {
				rows[i] = heldRow(w)
			}
			return rows
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(held) {
				return nil
			}
			return heldLines(held[i], s.kit.Env.Theme)
		},
		Empty: func() string {
			return tui.Waiting(loaded, failed, "No pending changes.")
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
				l.Confirm(applying(w), func() tea.Cmd { return answer(w, true) })
				return nil
			},
			"hub.edit": func(_ *cards.List, i int) tea.Cmd { return change(held[i]) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				w := held[i]
				l.Confirm(refusing(w), func() tea.Cmd { return answer(w, false) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return load() },
		},
	})
	list.ToggleDetail()
	return tea.Batch(s.hub.Push(list), load())
}
