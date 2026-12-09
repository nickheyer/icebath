package app

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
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

// jobPage is a job page that keeps every line, status, markdown text and fact a job writes, in order
type jobPage struct{ said []string }

func (p *jobPage) Line(text string, _ tui.Tone)      { p.said = append(p.said, text) }
func (p *jobPage) Status(text string)                { p.said = append(p.said, text) }
func (p *jobPage) Table([]render.Column, [][]string) {}
func (p *jobPage) Markdown(text string)              { p.said = append(p.said, text) }
func (p *jobPage) Facts(facts []render.Fact) {
	for _, fact := range facts {
		p.said = append(p.said, fact.Label+": "+fact.Value)
	}
}

// viewed returns the lines a tool view shows for a call with the arguments and the result, each made into JSON: the line beside the call
// and the head and rows of its result
func viewed(view toolsapp.View, failed bool, args, result any, look theme.Theme) []string {
	a, _ := json.Marshal(args)
	r, _ := json.Marshal(result)
	call := toolsapp.Call{Arguments: string(a), Result: string(r), Failed: failed}
	var lines []string
	if view.Line != nil {
		lines = append(lines, view.Line(call))
	}
	if view.Result != nil {
		if got := view.Result(call, 120, look); got != nil {
			lines = append(append(lines, got.Head), got.Rows...)
		}
	}
	return lines
}

// TestScreensDrawStoredTextSafely gives the skills screen stored text with an escape sequence, a carriage return, a bidi override and a
// TAG character in it, draws it, and checks that none of them reaches the drawn text: the page rows, details, actions and trailer, a
// skill's page and what it reads, the writes held for approval, the bundles, sources, trusted folders and the questions about them, the
// skill hub with its install and inspect pages, the pages a Settings search finds, a copy's diff, and the skill tools in a session.
func TestScreensDrawStoredTextSafely(t *testing.T) {
	look := theme.Plain()
	kit := &tui.Kit{Env: &cards.Env{Theme: look, Keys: keys.Default(), Ctx: t.Context()}}
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	screenOf := func(text string) *screen {
		skill := &skillsv1.Skill{Name: text, Description: text, Category: "notes", CategoryTitle: text, Source: text, Shown: text, Command: text,
			Path: text, Enabled: true, PythonSets: []*skillsv1.PythonSet{{Title: text, Unsupported: text}, {Title: text}}, UseCount: 2,
			LastActivity: at}
		s := &screen{kit: kit, markdown: render.NewMarkdown(), state: &skillsv1.ListResponse{Skills: []*skillsv1.Skill{skill},
			Categories: []*skillsv1.Category{{Name: "notes", Title: text, State: text, About: text}},
			Surfaces:   []*skillsv1.Surface{{Name: "web", Title: text}}, CreateDir: text, Project: text, ProjectSkills: 2}}
		s.derive()
		return s
	}
	drawsSafely(t, "the page rows, details, actions and trailer", func(text string) []string {
		s := screenOf(text)
		var lines []string
		for _, r := range []row{{category: s.state.GetCategories()[0]}, {skill: s.state.GetSkills()[0], about: described(text)}} {
			lines = append(append(lines, s.cells(r)...), s.detail(r)...)
		}
		for _, a := range s.acts() {
			lines = append(lines, a.title, a.value, a.about)
		}
		return append(lines, s.status())
	})
	drawsSafely(t, "a skill's page and what it reads", func(text string) []string {
		s := screenOf(text)
		skill := s.state.GetSkills()[0]
		lines := append(s.skillState(skill), origin(skill))
		for _, d := range s.deeds(text) {
			lines = append(lines, d.title, d.about)
		}
		for _, choice := range resetChoices(text) {
			lines = append(lines, choice.Title, choice.Detail)
		}
		read := reading{body: text, response: &skillsv1.ShowResponse{Skill: skill, SetupNote: text, Tags: []string{text}, Related: []string{text},
			Files: []string{text}, Findings: []*skillsv1.Finding{{Severity: "error", Message: text}},
			Blueprint: &skillsv1.Blueprint{Schedule: text, Deliver: text}, BlueprintError: text}}
		return append(lines, s.readBody(read, 120, look)...)
	})
	drawsSafely(t, "the writes held for approval", func(text string) []string {
		w := &skillsv1.Waiting{Id: "w1", Summary: text, Origin: "curator", Source: text, Reason: text, Created: at, Skills: []string{text},
			Diff: "Operation 1\n--- a/" + text + "\n+++ b/" + text + "\n@@ -1 +1 @@\n-" + text + "\n+" + text}
		lines := append(heldRow(w), heldLines(w, look)...)
		return append(lines, applying(w).Text, revised(w).Text, refusing(w).Text)
	})
	drawsSafely(t, "the bundles, sources, trusted folders and the questions about them", func(text string) []string {
		s := screenOf(text)
		b := &skillsv1.Bundle{Name: text, Slug: text, Skills: []string{text}, Description: text, Instruction: text, Path: text}
		lines := append(bundleRow(b), bundleLines(b)...)
		for _, field := range []string{"skills", "description", "instruction"} {
			lines = append(lines, s.bundleCells(b, field)...)
		}
		return append(lines, sourceDetail(&skillsv1.SkillTap{Repo: text, Path: text}), removingBundle(b).Text, removingSource(text).Text,
			trusting(text).Text, untrusting(text).Text, uninstalling(&skillsv1.Skill{Name: text}).Text, restoringCopy(text).Text,
			forgetting(text, "Its files stay untouched.").Text, pristine([]string{text, text}).Text)
	})
	drawsSafely(t, "the skill hub with its install and inspect pages", func(text string) []string {
		s := screenOf(text)
		hubbed := &skillsv1.HubSkill{Name: text, Description: text, Label: text, Source: text, Trust: "community", Tags: []string{text},
			Details: []string{text}, Identifier: text}
		lines := append(s.hubCells(hubRow{skill: hubbed}, 2), s.hubDetail(hubRow{skill: hubbed})...)
		for _, fact := range hubFacts(text, []string{text}) {
			lines = append(lines, fact.Label+": "+fact.Value)
		}
		for _, choice := range categoryChoices(&skillsv1.Pending{SkillsDir: text, Categories: []string{text}}) {
			lines = append(lines, choice.Title)
		}
		out := &jobPage{}
		said(out)(&skillsv1.Line{Text: text})
		inspected := s.inspected(out, text, &skillsv1.InspectResponse{Skill: hubbed, Preview: text}, nil)
		lines = append(append(lines, out.said...), inspected.Note, s.inspected(&jobPage{}, text, &skillsv1.InspectResponse{}, nil).Err.Error())
		for _, outcome := range []skillsv1.Outcome{skillsv1.Outcome_OUTCOME_NEEDS_NAME, skillsv1.Outcome_OUTCOME_STAGED,
			skillsv1.Outcome_OUTCOME_INSTALLED, skillsv1.Outcome_OUTCOME_FAILED, skillsv1.Outcome_OUTCOME_UNSPECIFIED} {
			page := &jobPage{}
			ended := s.staged(page, wanted{identifier: text}, &skillsv1.StageResponse{Outcome: outcome, Forceable: true,
				Pending: &skillsv1.Pending{Url: text, Name: text, Category: text, SkillsDir: text}}, nil)
			lines = append(append(lines, page.said...), ended.Note)
			if ended.Next != nil && ended.Next.Question != nil {
				lines = append(lines, ended.Next.Question.Text)
			}
		}
		return lines
	})
	drawsSafely(t, "the pages a Settings search finds and a copy's diff", func(text string) []string {
		s := screenOf(text)
		var lines []string
		for _, page := range pagesOf(s.state, []*skillsv1.Bundle{{Name: text, Slug: text, Skills: []string{text}}}) {
			lines = append(append(lines, page.Title, page.About), page.Trail...)
		}
		return append(lines, diffLines([]*skillsv1.FileDiff{{Path: text, Status: "modified",
			Diff: "--- a\n+++ b\n@@ -1 +1 @@\n-" + text + "\n+" + text + "\n " + text}, {Path: text, Status: "added"}}, 120, look)...)
	})
	drawsSafely(t, "the skill tools in a session", func(text string) []string {
		views := results{}.Views()
		listed, read, changed := views[0], views[1], views[2]
		lines := viewed(listed, false, map[string]any{"category": text}, map[string]any{"categories": []string{text},
			"skills": []map[string]any{{"name": text, "description": text, "category": text}, {"name": text, "description": text}}}, look)
		lines = append(lines, viewed(read, false, map[string]any{"name": text, "file_path": text}, map[string]any{"file": text, "content": text}, look)...)
		lines = append(lines, viewed(read, false, map[string]any{"name": text}, map[string]any{"content": "---\nname: x\n---\n" + text,
			"description": text, "linked_files": map[string][]string{"references": {text}}, "missing_required_environment_variables": []string{text},
			"missing_credential_files": []string{text}, "setup_help": text}, look)...)
		lines = append(lines, viewed(read, true, map[string]any{"name": text}, map[string]any{"error": text}, look)...)
		one := map[string]any{"operations": []map[string]any{{"action": "patch", "name": text, "file_path": text, "absorbed_into": text}}}
		two := map[string]any{"operations": []map[string]any{{"action": "patch", "name": text}, {"action": text, "name": "other " + text}}}
		lines = append(lines, viewed(changed, false, one, map[string]any{}, look)...)
		lines = append(lines, viewed(changed, false, two, map[string]any{"results": []map[string]any{{"action": "patch", "name": text,
			"file_path": text}, {"action": text, "name": text}}}, look)...)
		lines = append(lines, viewed(changed, true, two, map[string]any{"error": "Change 1 (patch) failed: " + text, "failed_index": 0}, look)...)
		return append(lines, viewed(changed, true, one, map[string]any{"error": text}, look)...)
	})
}

// TestFieldsLeftAsTheyOpenedKeepTheStoredText shows that a typed field of a stored text that the user left as it opened, safe to draw,
// sends the stored text, and a field the user changed sends what the user typed
func TestFieldsLeftAsTheyOpenedKeepTheStoredText(t *testing.T) {
	opened := drawable(hostile)
	if got := kept(strings.TrimSpace(opened), opened, hostile); got != hostile {
		t.Errorf("a field left as it opened sends %q, want the stored text", got)
	}
	if got := kept("Plan the release again", opened, hostile); got != "Plan the release again" {
		t.Errorf("a changed field sends %q, want what was typed", got)
	}
}
