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

// Subcommand argument for pending skill approvals
const heldArg = "pending"

// Maps a pending write origin to a display label.
func whoAsked(name string) string {
	switch name {
	case "background_review":
		return "A review"
	case "curator":
		return "The curator"
	}
	return "The agent"
}

// heldLines formats a pending write's metadata and sanitized diff for the detail pane.
func heldLines(w *skillsv1.Waiting, t theme.Theme) []string {
	where := ""
	if source := plain(w.GetSource()); source != "" {
		where = " in " + source
	}
	head := []string{render.Heading(plain(w.GetSummary()), t),
		render.Dim(whoAsked(w.GetOrigin())+" requested"+where+" "+strs.Relative(w.GetCreated().AsTime())+". "+drawable(w.GetReason()), t)}
	if w.GetRevised() {
		head = append(head, render.Warm("Edited by you since request.", t))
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

// heldRow formats the table cells for a pending write.
func heldRow(w *skillsv1.Waiting) []string {
	return []string{strs.Relative(w.GetCreated().AsTime()), plain(strings.Join(w.GetSkills(), ", ")), plain(w.GetSummary())}
}

// applying builds the confirmation prompt before applying a pending write and its preceding queued writes.
func applying(w *skillsv1.Waiting) cards.Question {
	return cards.Question{Text: "Apply " + plain(w.GetSummary()) + "? Earlier pending changes to the same skill will be applied first.", Verb: "Apply"}
}

// revised builds the confirmation prompt after editing a pending write.
func revised(w *skillsv1.Waiting) cards.Question {
	return cards.Question{Text: "Apply your revised change now? " + plain(w.GetSummary()), Verb: "Apply"}
}

// refusing builds the confirmation prompt before rejecting a pending write.
func refusing(w *skillsv1.Waiting) cards.Question {
	return cards.Question{Text: "Reject " + plain(w.GetSummary()) + "? No changes will be written.", Verb: "Reject", Deletes: true}
}

// Opens the pending approvals view to inspect, approve, edit, or reject queued skill writes.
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
				if err == nil {
					held = response.GetWrites()
				}
				list.Refresh()
				if err != nil {
					return s.hub.Fail(lang.Reason(err))
				}
				return nil
			}
		})
	}
	// Submits an approval decision and reloads the queue since related writes may also resolve.
	answer := func(w *skillsv1.Waiting, approve bool) tea.Cmd {
		busy := "Rejecting..."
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
	// Opens pending write operations in an editor, saves revisions, and prompts to apply.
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
			return []wm.Hint{{Action: "hub.use", Label: "approve"}, {Action: "hub.edit", Label: "change"}, {Action: "hub.remove", Label: "reject"}}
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
