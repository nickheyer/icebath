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

// hostile is stored text with a color and a window title escape sequence, a carriage return, a bidi override and a hidden TAG character
// in it. calm is the same words with the line break that the carriage return makes, which is what a screen draws in its place.
const (
	hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\U0000202E\U000E0041"
	calm    = "Plan the\nrelease"
)

// colors matches the color sequences a theme draws with, which are no part of the drawn text
var colors = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// drawsSafely checks one kind of site, where draw returns what the screen draws for the stored text: the hostile text draws exactly as the
// calm text does, its words stay, and no escape sequence, carriage return, bell, bidi control or TAG character reaches the drawn text.
func drawsSafely(t *testing.T, site string, draw func(text string) []string) {
	t.Helper()
	got, want := strings.Join(draw(hostile), "\n"), strings.Join(draw(calm), "\n")
	if got != want {
		t.Errorf("%s draws the stored text as %q, want %q", site, got, want)
	}
	bare := colors.ReplaceAllString(got, "")
	if !strings.Contains(bare, "Plan the") || !strings.Contains(bare, "release") {
		t.Errorf("%s lost the stored words: %q", site, bare)
	}
	if strings.ContainsFunc(bare, func(r rune) bool {
		return r == 0x1b || r == '\r' || r == 0x07 || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r >= 0xe0000 && r <= 0xe007f
	}) {
		t.Errorf("%s draws %q", site, bare)
	}
}

// drawnField returns what a form draws for a field: its label, its help, its text, the words for its choice or for each item of its list,
// and every choice it offers with its meaning. A choice or an item reads as the choice's label, then as the field's Says makes it, then
// as itself, the way the form reads it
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

// entries returns what the list draws for each of a list's rows: its cells, the lines under the list and its facts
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

// board returns a page with a board read whose name, column, project, profiles and every task's text are text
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

// TestScreensDrawStoredTextSafely gives the kanban screen stored text with an escape sequence, a carriage return, a bidi override and a
// TAG character in it, draws it, and checks that none of them reaches the drawn text: the board's rows, headings, details, facts and
// trailer, a task's page with its links, comments, attempts, files and warnings, a warning's remedies, the moves, the profiles and the
// questions asked about a task, the forms of a task and of a board, the boards page, the events, and the output of a /kanban command.
func TestScreensDrawStoredTextSafely(t *testing.T) {
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	drawsSafely(t, "the board's rows, headings, details, facts and trailer", func(text string) []string {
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
	drawsSafely(t, "a task's page", func(text string) []string {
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
	drawsSafely(t, "a warning's remedies and the questions asked about a task", func(text string) []string {
		var lines []string
		for _, choice := range remedyChoices([]*kanbanv1.Action{{Label: text, Command: text}, {Label: "see /settings " + text, Kind: "command"},
			{Label: text, Suggested: true}}) {
			lines = append(lines, choice.Title, choice.Detail)
		}
		task := &kanbanv1.Row{Title: text, Status: running, Live: true}
		return append(lines, reclaiming(task).Text, removing(task).Text, removing(&kanbanv1.Row{Title: text, Status: archived}).Text,
			handing(task, text).Text, handing(&kanbanv1.Row{Title: text, Status: running}, "").Text)
	})
	drawsSafely(t, "the moves and the profiles a task can go to", func(text string) []string {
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
	drawsSafely(t, "the forms of a task and of a board", func(text string) []string {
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
	drawsSafely(t, "the boards page", func(text string) []string {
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
	drawsSafely(t, "the events", func(text string) []string {
		look := theme.Plain()
		e := &kanbanv1.Event{Id: 1, Task: text, Title: text, Kind: text, Payload: text, At: at, Assignee: text, Run: 2}
		lines := append(eventCells(e, true, look), eventCells(&kanbanv1.Event{Task: text, Kind: text, At: at}, true, look)...)
		lines = append(lines, eventLines(e, look)...)
		for _, fact := range eventFacts(e) {
			lines = append(lines, fact.Label+": "+fact.Value)
		}
		return append(lines, narrowed(text, text, []string{text}))
	})
	drawsSafely(t, "the output of a /kanban command", func(text string) []string {
		said := board(t, text).output(text, text+"\n"+text)
		return []string{said.Title(), said.View(120, 40)}
	})
}

// TestFormsLeftAsTheyOpenedChangeNothing sends the forms of a task and of a board whose stored text is hostile as they opened: the safe
// text the fields show changes nothing, and a field the user changed sends what the user typed
func TestFormsLeftAsTheyOpenedChangeNothing(t *testing.T) {
	p := board(t, hostile)
	task := p.view.GetTasks()[0]
	values := map[string]string{}
	for _, fd := range p.taskFields(task, false, nil, nil) {
		values[fd.ID] = fd.Value
	}
	if request := edited(task, values); request.Title != nil || request.Body != nil || request.Priority != nil || request.Writable != nil {
		t.Errorf("the task form sent as it opened saves %v", request)
	}
	values["title"] = "Plan the release again"
	if request := edited(task, values); request.GetTitle() != "Plan the release again" || request.Body != nil {
		t.Errorf("a changed title saves %v, want the typed title alone", request)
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
		t.Errorf("the board form sent as it opened saves %v", request)
	}
	values["description"] = "Plan the release"
	if boardChanges(b, values, request); request.GetDescription() != "Plan the release" || request.Name != nil {
		t.Errorf("a changed description saves %v, want the typed description alone", request)
	}
}
