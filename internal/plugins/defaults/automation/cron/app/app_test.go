package app

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	runnerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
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

// plainKit returns a kit that draws in the plain look
func plainKit(t *testing.T) *tui.Kit {
	return &tui.Kit{Env: &cards.Env{Theme: theme.Plain(), Keys: keys.Default(), Ctx: t.Context()}}
}

// TestScreensDrawStoredTextSafely gives the jobs screen stored text with an escape sequence, a carriage return, a bidi override and a TAG
// character in it, draws it, and checks that none of them reaches the drawn text: the list rows and the trailer, a suggestion's and a
// job's details and facts, a job's menu and the questions asked about it, the form of a job with the lists it picks from, the notepad and
// a note's form, the blueprints and a blueprint's form, a suggestion, the incidents, the ledger attempts and an attempt's page, a run's
// page, and the lines the jobs tool shows in a session.
func TestScreensDrawStoredTextSafely(t *testing.T) {
	kit := plainKit(t)
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	drawsSafely(t, "the list rows and the trailer", func(text string) []string {
		j := &jobs{kit: kit, scheduler: text, suggestions: []*cronv1.Suggestion{{Title: text, Schedule: text}},
			jobs: []*cronv1.Job{{Title: text, Schedule: text}}}
		var lines []string
		for _, row := range j.rows() {
			lines = append(lines, row...)
		}
		return append(lines, j.status())
	})
	drawsSafely(t, "the details and facts of a suggestion and of a job", func(text string) []string {
		j := &jobs{kit: kit, suggestions: []*cronv1.Suggestion{{Title: text, Description: text, Schedule: text, Prompt: text, Source: "agent"}},
			jobs: []*cronv1.Job{{Title: text, Meaning: text, LastRun: at, LastSaid: text, FailureStreak: 2,
				Incident: &cronv1.Incident{Id: text, State: text, Kind: text, Failures: 2, First: at}, HeldBy: text, HeldUntil: at, State: "paused",
				ResumeAt: at, Pinned: true, Model: text, Provider: text, LastError: text, LastDeliveryError: text, PausedReason: text, Repeat: text,
				Deliver: text, Skills: []string{text, text}, Prompt: text}}}
		var lines []string
		for i := range 2 {
			lines = append(lines, j.detail(i)...)
			for _, fact := range j.facts(i) {
				lines = append(lines, fact.Label+": "+fact.Value)
			}
		}
		return lines
	})
	drawsSafely(t, "a job's menu and the questions asked about it", func(text string) []string {
		j := &jobs{kit: kit}
		job := &cronv1.Job{Title: text, Schedule: text, Deliver: text, HeldBy: text, State: "scheduled"}
		lines := j.about(job)
		for _, choice := range j.offered(job) {
			lines = append(lines, choice.Title, choice.Detail)
		}
		return append(lines, removing(job).Text, lifting(text).Text, acking(&cronv1.Incident{Id: text}).Text)
	})
	drawsSafely(t, "the form of a job and the lists it picks from", func(text string) []string {
		j := &jobs{kit: kit, jobs: []*cronv1.Job{{Id: "other", Title: text}}}
		job := &cronv1.Job{Id: "this", Title: text, Name: text, Prompt: text, Schedule: text, Deliver: text, FailureDeliver: text,
			Skills: []string{"known", text}, Writable: []string{text}, Model: text, Provider: text, Effort: text, Speed: text, Workdir: text,
			Restricted: true, Toolsets: []string{"web", text}, Script: text, Interpreter: text, Monitor: text, ContextFrom: []string{"other", text},
			CatchUp: text, Timezone: text}
		skills := []cards.Choice{{Value: "known", Label: text, Meaning: text}}
		toolsets := []cards.Choice{{Value: "web", Label: text, Meaning: text}}
		var lines []string
		for _, fd := range j.fields(job, false, skills, toolsets) {
			lines = append(lines, drawnField(fd)...)
		}
		return lines
	})
	drawsSafely(t, "the notepad and a note's form", func(text string) []string {
		notes := map[string]string{text: text}
		var lines []string
		for _, choice := range noteChoices(notes) {
			lines = append(lines, choice.Title, choice.Detail)
		}
		form := (&jobs{kit: kit}).note(&cronv1.Job{Title: text}, notes, text)
		values := form.Values()
		return append(lines, form.Title(), values["key"], values["value"])
	})
	drawsSafely(t, "the blueprints and a blueprint's form", func(text string) []string {
		b := &cronv1.Blueprint{Key: "digest", Title: text, Description: text, Plugin: text, Category: text, Deliver: text,
			Slots: []*cronv1.Slot{{Name: "topic", Label: text, Default: text, Help: text},
				{Name: "tone", Label: text, Default: text, Options: []string{text, "plain"}, Strict: true},
				{Name: "mood", Label: text, Default: "calm " + text, Options: []string{"plain"}, Strict: true}}}
		var lines []string
		for _, choice := range blueprintChoices([]*cronv1.Blueprint{b}) {
			lines = append(lines, choice.Title, choice.Detail, choice.Group)
		}
		for _, fd := range (&jobs{kit: kit}).slots(b) {
			lines = append(lines, drawnField(fd)...)
		}
		return lines
	})
	drawsSafely(t, "a suggestion", func(text string) []string {
		return suggested(&cronv1.Suggestion{Title: text, Description: text, Schedule: text, Prompt: text})
	})
	drawsSafely(t, "the incidents", func(text string) []string {
		var lines []string
		for _, choice := range incidentChoices([]*cronv1.Incident{{Id: text, State: text, Error: text, Failures: 3, Last: at}}) {
			lines = append(lines, choice.Title, choice.Detail)
		}
		return append(lines, incidentWords(&cronv1.Incident{Id: text, State: text, Kind: text, Failures: 1, First: at}))
	})
	drawsSafely(t, "the ledger attempts and an attempt's page", func(text string) []string {
		var lines []string
		for _, choice := range attemptChoices([]*runnerv1.Attempt{{Id: "a1", Kind: "delivery", Address: text, Number: 1, Claimed: at, Outcome: text},
			{Id: "a2", Kind: "run", Number: 2, Claimed: at, Status: text}}) {
			lines = append(lines, choice.Title, choice.Detail)
		}
		page := (&jobs{kit: kit}).attempt(text, &runnerv1.Attempt{Status: text, Session: text, Address: text, Outcome: text, Error: text,
			Started: at})
		return append(lines, page.Title(), page.View(120, 40))
	})
	drawsSafely(t, "a run's page", func(text string) []string {
		page := (&jobs{kit: kit, markdown: render.NewMarkdown()}).output(text, text)
		return []string{page.Title(), page.View(120, 40)}
	})
	drawsSafely(t, "the lines the jobs tool shows", func(text string) []string {
		var lines []string
		for _, c := range []struct{ args, result any }{
			{map[string]any{"action": "create", "name": text, "prompt": text},
				map[string]any{"job": map[string]any{"name": text, "schedule": text, "prompt": text}}},
			{map[string]any{"action": "list"}, map[string]any{"jobs": []map[string]any{{"name": text, "schedule": text, "state": "scheduled"}}}},
			{map[string]any{"action": "note", "key": text, "value": text}, map[string]any{"name": text}},
			{map[string]any{"action": text}, map[string]any{}},
		} {
			args, _ := json.Marshal(c.args)
			result, _ := json.Marshal(c.result)
			call := toolsapp.Call{Arguments: string(args), Result: string(result)}
			lines = append(lines, jobLine(call))
			if shown := jobResult(call, 120, kit.Env.Theme); shown != nil {
				lines = append(append(lines, shown.Head), shown.Rows...)
			}
		}
		return lines
	})
}

// TestFormLeftAsItOpenedChangesNothing opens the form of a job whose stored text is hostile and sends it as it opened: the safe text the
// fields show changes nothing, and a field the user changed sends what the user typed
func TestFormLeftAsItOpenedChangesNothing(t *testing.T) {
	j := &jobs{kit: plainKit(t)}
	job := &cronv1.Job{Id: "this", Name: hostile, Prompt: hostile, Schedule: hostile, Model: hostile, Workdir: hostile, Timezone: hostile,
		Deliver: hostile, Skills: []string{hostile}, Speed: hostile}
	fields := j.fields(job, false, nil, nil)
	values := map[string]string{}
	for _, fd := range fields {
		values[fd.ID] = fd.Value
	}
	if changes, problem := j.changes(fields, values, false); problem != "" || !proto.Equal(changes, &cronv1.Changes{}) {
		t.Errorf("the form sent as it opened changes %v, problem %q", changes, problem)
	}
	values["prompt"] = "Plan the release again"
	changes, _ := j.changes(fields, values, false)
	if changes.GetPrompt() != "Plan the release again" || changes.Name != nil || changes.Schedule != nil {
		t.Errorf("a changed prompt sends %v, want the typed prompt alone", changes)
	}
}

// TestNoteLeftAsItOpenedKeepsTheStoredNote saves a note whose key and value are hostile from its form as it opened: the note keeps its
// stored key and value and stays where it is. A key and a value the user typed are saved, and the note moves to the new key
func TestNoteLeftAsItOpenedKeepsTheStoredNote(t *testing.T) {
	notes := map[string]string{hostile: hostile}
	form := (&jobs{kit: plainKit(t)}).note(&cronv1.Job{}, notes, hostile)
	if key, value, moved := noteChange(notes, hostile, form.Values()); key != hostile || value != hostile || moved {
		t.Errorf("a note left as it opened saves under %q with %q, moved %v, want its stored key and value in place", key, value, moved)
	}
	values := form.Values()
	values["key"], values["value"] = "release", "Plan"
	if key, value, moved := noteChange(notes, hostile, values); key != "release" || value != "Plan" || !moved {
		t.Errorf("a note given another key and value saves under %q with %q, moved %v", key, value, moved)
	}
	if key, value, moved := noteChange(map[string]string{}, "", map[string]string{"key": "fresh", "value": "words"}); key != "fresh" ||
		value != "words" || moved {
		t.Errorf("a new note saves under %q with %q, moved %v", key, value, moved)
	}
}
