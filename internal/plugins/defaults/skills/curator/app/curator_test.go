package app

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/skills"
	curatorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/curator/v1"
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

// jobPage is a job page that keeps every line, status, markdown text and fact a run writes, in order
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

// TestScreensDrawStoredTextSafely gives the curator screen stored text with an escape sequence, a carriage return, a bidi override and a
// TAG character in it, draws it, and checks that none of them reaches the drawn text: the latest run, a run's job page and its page, the
// runs, the skills and a skill's page with the question before it goes, the changes, the cleanup, the pages a Settings search finds, and
// the snapshots with a snapshot's page and its diffs.
func TestScreensDrawStoredTextSafely(t *testing.T) {
	look := theme.Plain()
	kit := &tui.Kit{Env: &cards.Env{Theme: look, Keys: keys.Default(), Ctx: t.Context()}}
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	ran := func(text string) *curatorv1.Run {
		return &curatorv1.Run{Id: "r1", Started: at, Ended: at, Summary: text, Failure: text, Snapshot: text, Words: text,
			Merges: []*curatorv1.Merge{{From: text, Into: text}}, Stale: []string{text}, Revived: []string{text}, Archived: []string{text},
			Deleted: []string{text}, Created: []string{text}, Changed: []string{text}}
	}
	drawsSafely(t, "the latest run, the runs and a run's page", func(text string) []string {
		p := &page{kit: kit, markdown: render.NewMarkdown(), state: &curatorv1.StateResponse{History: []*curatorv1.Run{ran(text)}}}
		lines := p.latest()
		for _, row := range runRows(p.state.GetHistory(), look) {
			lines = append(lines, row...)
		}
		view := p.runView("r1")
		return append(lines, view.Title(), view.View(120, 60))
	})
	drawsSafely(t, "a run's job page", func(text string) []string {
		out := &jobPage{}
		outcome := &tui.Outcome{}
		for _, event := range []*curatorv1.RunEvent{
			{Kind: &curatorv1.RunEvent_Line{Line: &curatorv1.Line{Text: text}}},
			{Kind: &curatorv1.RunEvent_Status{Status: text}},
			{Kind: &curatorv1.RunEvent_Done{Done: ran(text)}},
		} {
			runEvent(out, event, outcome)
		}
		done := &tui.Outcome{}
		runEvent(out, &curatorv1.RunEvent{Kind: &curatorv1.RunEvent_Done{Done: &curatorv1.Run{Summary: text}}}, done)
		return append(out.said, outcome.Note, done.Note)
	})
	drawsSafely(t, "the skills and a skill's page", func(text string) []string {
		s := &curatorv1.Skill{Name: text, Description: text, State: skills.StateActive, Eligible: true, Needed: true, Uses: 2}
		p := &page{kit: kit, named: map[string]*curatorv1.Skill{text: s}}
		cells, detail := skillRow(s, look)
		lines := append(cells, detail...)
		for _, act := range p.skillActs(text) {
			lines = append(append(lines, act.title, act.about), act.lines...)
		}
		return append(lines, p.skillView(text).Title(), archiving(s).Text, archiving(&curatorv1.Skill{Name: text}).Text)
	})
	drawsSafely(t, "the changes, the cleanup and the pages a search finds", func(text string) []string {
		c := &curatorv1.Change{Id: "c1", When: at, Actor: text, Action: text, Skill: text, Into: text, Before: 1, After: 2}
		lines := append(changeRow(c), changeDetail(c), takingBack(c).Text)
		for _, fact := range changeFacts(c) {
			lines = append(lines, fact.Label+": "+fact.Value)
		}
		for _, row := range pruned([]string{text, text}) {
			lines = append(lines, row...)
		}
		for _, found := range statePages(&curatorv1.StateResponse{Skills: []*curatorv1.Skill{{Name: text, Description: "words"}}}) {
			lines = append(lines, found.Title)
		}
		return lines
	})
	drawsSafely(t, "the snapshots and a snapshot's page", func(text string) []string {
		p := &page{kit: kit}
		snap := &curatorv1.Snapshot{Id: text, Reason: text, Created: at, Bytes: 10, SkillFiles: 2}
		change := &curatorv1.FileChange{Path: text, Kind: "changed", Diff: "--- a/" + text + "\n+++ b/" + text + "\n@@ -1 +1 @@\n-" + text + "\n+" + text +
			"\n " + text}
		diff := &curatorv1.SnapshotDiffResponse{Against: text, Changes: []*curatorv1.FileChange{change}, Skills: []string{text}}
		lines := append(p.snapshotCells(snap, look), p.snapshotDetail(snap, look)...)
		lines = append(lines, p.snapSummary(snap, diff, look)...)
		lines = append(lines, restoring(snap, text).Text, folderTitle(text))
		lines = append(lines, changeCells(change, look)...)
		return append(lines, diffLines(change, look)...)
	})
}
