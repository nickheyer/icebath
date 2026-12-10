package app

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	kanbanv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// hostile contains ANSI escapes, carriage returns, bidi overrides, and hidden TAG characters;
// calm is the expected sanitized text.
const (
	hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\U0000202E\U000E0041"
	calm    = "Plan the\nrelease"
)

// colors matches ANSI SGR color sequences emitted by themes.
var colors = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// drawsSafely verifies that draw sanitizes hostile input to match calm without leaking control sequences.
func drawsSafely(t *testing.T, site string, draw func(text string) []string) {
	t.Helper()
	got, want := strings.Join(draw(hostile), "\n"), strings.Join(draw(calm), "\n")
	if got != want {
		t.Errorf("%s rendered %q, want %q", site, got, want)
	}
	bare := colors.ReplaceAllString(got, "")
	if !strings.Contains(bare, "Plan the") || !strings.Contains(bare, "release") {
		t.Errorf("%s dropped expected text: %q", site, bare)
	}
	if strings.ContainsFunc(bare, func(r rune) bool {
		return r == 0x1b || r == '\r' || r == 0x07 || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r >= 0xe0000 && r <= 0xe007f
	}) {
		t.Errorf("%s leaked control characters: %q", site, bare)
	}
}

// drawnField collects all rendered text for a form field.
func drawnField(fd cards.Field) []string {
	words := func(item string) string {
		for _, c := range fd.Choices {
			if c.Value == item && c.Label != "" {
				return c.Label
			}
		}
		if fd.Says != nil {
			return fd.Says(item)
		}
		return item
	}
	lines := []string{fd.Label, fd.Help}
	switch fd.Kind {
	case cards.FieldChoice:
		lines = append(lines, words(fd.Value))
	case cards.FieldList:
		for _, item := range cards.ItemsOf(fd.Value) {
			lines = append(lines, words(item))
		}
	default:
		lines = append(lines, fd.Value)
	}
	for _, c := range fd.Choices {
		lines = append(lines, c.Label, c.Meaning)
	}
	return lines
}

// entries collects all rendered cells, details, and facts from sheet rows.
func entries(rows []entry) []string {
	var lines []string
	for _, e := range rows {
		lines = append(append(lines, e.cells...), e.detail...)
		for _, fact := range e.facts {
			lines = append(lines, fact.Label+": "+fact.Value)
		}
	}
	return lines
}

// board constructs a test page populated with text in every user-visible field.
func board(t *testing.T, text string) *page {
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	kit := &tui.Kit{Env: &cards.Env{Theme: theme.Plain(), Keys: keys.Default(), Ctx: t.Context()}}
	task := &kanbanv1.Row{Id: text, Title: text, Status: "blocked", BlockKind: text, Assignee: text, Priority: 2, CreatedBy: text, Created: at,
		Skills: []string{text}, Model: text, Provider: text, Effort: text, Result: text, LastError: text, Tenant: text, Body: text, Workspace: text,
		Branch: text, Project: text, Writable: []string{text}, Completed: at}
	other := &kanbanv1.Row{Id: "other", Title: text, Status: text, Assignee: text, Created: at, Started: at}
	return &page{kit: kit, loaded: true, moves: map[string][]*kanbanv1.Move{}, learning: map[string]bool{},
		view: &kanbanv1.TasksResponse{Board: "work", Name: text, Columns: []*kanbanv1.Column{{Key: "blocked", Label: text}},
			Tasks: []*kanbanv1.Row{task, other}, Assignees: []string{text}, Projects: []*kanbanv1.Project{{Id: "site", Title: text}},
			Project: "web", ProjectTitle: text}}
}

// TestScreensDrawStoredTextSafely verifies that all kanban views sanitize control and bidi sequences.
func TestScreensDrawStoredTextSafely(t *testing.T) {
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	drawsSafely(t, "board rows, headings, details, facts, and footer", func(text string) []string {
		p := board(t, text)
		p.order()
		var lines []string
		for _, row := range p.made() {
			lines = append(lines, row...)
		}
		lines = append(lines, p.groups...)
		for _, task := range p.rows {
			lines = append(lines, p.about(task)...)
			for _, fact := range p.taskFacts(task, false) {
				lines = append(lines, fact.Label+": "+fact.Value)
			}
		}
		return append(lines, p.status())
	})
	drawsSafely(t, "task sheet", func(text string) []string {
		p := board(t, text)
		linked := &kanbanv1.Row{Id: "linked", Title: text, Status: text, Assignee: text}
		s := &sheet{p: p, id: text, read: &kanbanv1.TaskResponse{Task: p.view.GetTasks()[0], Parents: []*kanbanv1.Row{linked},
			Children: []*kanbanv1.Row{linked}, Comments: []*kanbanv1.Comment{{Id: 1, Author: text, Body: text, At: at}},
			Runs: []*kanbanv1.Run{{Id: 2, Profile: text, Outcome: text, Summary: text, Error: text, Started: at, Ended: at, Session: "s1",
				Lane: review}},
			Attachments: []*kanbanv1.Attachment{{Id: 3, Name: text, ContentType: text, Size: 10, By: text, Path: text, At: at}},
			Warnings: []*kanbanv1.Warning{{Kind: "stuck", Severity: text, Title: text, Detail: text,
				Actions: []*kanbanv1.Action{{Label: text, Command: text}}}},
			Moves: []*kanbanv1.Move{{Verb: complete, To: "done", About: text}}}}
		return append(entries(s.made()), s.status())
	})
	drawsSafely(t, "warning remedies and confirmation prompts", func(text string) []string {
		var lines []string
		for _, choice := range remedyChoices([]*kanbanv1.Action{{Label: text, Command: text}, {Label: "see /settings " + text, Kind: "command"},
			{Label: text, Suggested: true}}) {
			lines = append(lines, choice.Title, choice.Detail)
		}
		task := &kanbanv1.Row{Title: text, Status: running, Live: true}
		return append(lines, reclaiming(task).Text, removing(task).Text, removing(&kanbanv1.Row{Title: text, Status: archived}).Text,
			handing(task, text).Text, handing(&kanbanv1.Row{Title: text, Status: running}, "").Text)
	})
	drawsSafely(t, "moves and assignees", func(text string) []string {
		p := board(t, text)
		var lines []string
		for _, choice := range p.moveChoices([]*kanbanv1.Move{{Verb: block, To: "blocked", About: text}, {Verb: "specify", To: text}}) {
			lines = append(lines, choice.Title, choice.Detail)
		}
		for _, choice := range p.people(text) {
			lines = append(lines, choice.Title)
		}
		for _, choice := range p.linking() {
			lines = append(lines, choice.Label)
		}
		return lines
	})
	drawsSafely(t, "task and board forms", func(text string) []string {
		p := board(t, text)
		p.order()
		var lines []string
		skills := []cards.Choice{{Value: "known", Label: text, Meaning: text}}
		for _, fd := range p.taskFields(p.view.GetTasks()[0], false, nil, nil) {
			lines = append(lines, drawnField(fd)...)
		}
		for _, fd := range p.taskFields(&kanbanv1.Row{}, true, []string{"other", text}, skills) {
			lines = append(lines, drawnField(fd)...)
		}
		s := &shelf{p: p, projects: []*kanbanv1.Project{{Id: "site", Title: text}}}
		b := &kanbanv1.Board{Slug: "work", Name: text, Description: text, Icon: text, Color: text, Workdir: text, Project: "gone",
			ProjectTitle: text, Writable: []string{text}}
		for _, fd := range s.boardFields(b, false) {
			lines = append(lines, drawnField(fd)...)
		}
		return lines
	})
	drawsSafely(t, "boards list", func(text string) []string {
		p := board(t, text)
		b := &kanbanv1.Board{Slug: text, Name: text, Description: text, Icon: text, Color: text, Workdir: text, Project: "site",
			ProjectTitle: text, Total: 2, Counts: map[string]int32{"blocked": 1, text: 1}}
		s := &shelf{p: p, shown: []*kanbanv1.Board{b, {Slug: text, Archived: true}}}
		var lines []string
		for i := range 3 {
			if b := s.board(i); b != nil {
				lines = append(lines, s.cells(b)...)
			}
			lines = append(lines, s.detail(i)...)
			for _, fact := range s.facts(i) {
				lines = append(lines, fact.Label+": "+fact.Value)
			}
		}
		return append(lines, restoring(b).Text, unboarding(b).Text, unboarding(&kanbanv1.Board{Slug: text, Archived: true}).Text)
	})
	drawsSafely(t, "events feed", func(text string) []string {
		look := theme.Plain()
		e := &kanbanv1.Event{Id: 1, Task: text, Title: text, Kind: text, Payload: text, At: at, Assignee: text, Run: 2}
		lines := append(eventCells(e, true, look), eventCells(&kanbanv1.Event{Task: text, Kind: text, At: at}, true, look)...)
		lines = append(lines, eventLines(e, look)...)
		for _, fact := range eventFacts(e) {
			lines = append(lines, fact.Label+": "+fact.Value)
		}
		return append(lines, narrowed(text, text, []string{text}))
	})
	drawsSafely(t, "/kanban command output", func(text string) []string {
		said := board(t, text).output(text, text+"\n"+text)
		return []string{said.Title(), said.View(120, 40)}
	})
}

// TestFormsLeftAsTheyOpenedChangeNothing verifies that unchanged sanitized fields produce empty update requests.
func TestFormsLeftAsTheyOpenedChangeNothing(t *testing.T) {
	p := board(t, hostile)
	task := p.view.GetTasks()[0]
	values := map[string]string{}
	for _, fd := range p.taskFields(task, false, nil, nil) {
		values[fd.ID] = fd.Value
	}
	if request := edited(task, values); request.Title != nil || request.Body != nil || request.Priority != nil || request.Writable != nil {
		t.Errorf("unchanged task form produced non-empty updates: %v", request)
	}
	values["title"] = "Plan the release again"
	if request := edited(task, values); request.GetTitle() != "Plan the release again" || request.Body != nil {
		t.Errorf("changed title produced %v, want only title updated", request)
	}
	b := &kanbanv1.Board{Slug: "work", Name: hostile, Description: hostile, Icon: hostile, Color: hostile, Workdir: hostile, Project: "gone",
		Writable: []string{hostile}}
	values = map[string]string{}
	for _, fd := range (&shelf{p: p}).boardFields(b, false) {
		values[fd.ID] = fd.Value
	}
	request := &kanbanv1.SaveBoardRequest{Slug: "work"}
	if boardChanges(b, values, request); request.Name != nil || request.Description != nil || request.Icon != nil || request.Color != nil ||
		request.Workdir != nil || request.Project != nil || request.Writable != nil {
		t.Errorf("unchanged board form produced non-empty updates: %v", request)
	}
	values["description"] = "Plan the release"
	if boardChanges(b, values, request); request.GetDescription() != "Plan the release" || request.Name != nil {
		t.Errorf("changed description produced %v, want only description updated", request)
	}
}
