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

// hostile embeds ANSI color/title escapes, carriage return, bidi override, and a hidden Unicode tag character.
// calm represents the same plain text after terminal sanitization.
const (
	hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\U0000202E\U000E0041"
	calm    = "Plan the\nrelease"
)

// colors matches ANSI SGR color sequences emitted by the UI theme.
var colors = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// drawsSafely verifies that rendering hostile stored text produces the same lines as calm text
// and strips all terminal escape sequences, carriage returns, bells, bidi controls, and tag characters.
func drawsSafely(t *testing.T, site string, draw func(text string) []string) {
	t.Helper()
	got, want := strings.Join(draw(hostile), "\n"), strings.Join(draw(calm), "\n")
	if got != want {
		t.Errorf("%s rendered hostile text as %q, want %q", site, got, want)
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

// jobPage captures lines, statuses, markdown, and facts emitted by a run job in order.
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

// TestScreensDrawStoredTextSafely verifies that every curator UI surface sanitizes control and bidi sequences in stored text.
func TestScreensDrawStoredTextSafely(t *testing.T) {
	look := theme.Plain()
	kit := &tui.Kit{Env: &cards.Env{Theme: look, Keys: keys.Default(), Ctx: t.Context()}}
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	ran := func(text string) *curatorv1.Run {
		return &curatorv1.Run{Id: "r1", Started: at, Ended: at, Summary: text, Failure: text, Snapshot: text, Words: text,
			Merges: []*curatorv1.Merge{{From: text, Into: text}}, Stale: []string{text}, Revived: []string{text}, Archived: []string{text},
			Deleted: []string{text}, Created: []string{text}, Changed: []string{text}}
	}
	drawsSafely(t, "latest run, runs table, and run page", func(text string) []string {
		p := &page{kit: kit, markdown: render.NewMarkdown(), state: &curatorv1.StateResponse{History: []*curatorv1.Run{ran(text)}}}
		lines := p.latest()
		for _, row := range runRows(p.state.GetHistory(), look) {
			lines = append(lines, row...)
		}
		view := p.runView("r1")
		return append(lines, view.Title(), view.View(120, 60))
	})
	drawsSafely(t, "run job page", func(text string) []string {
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
	drawsSafely(t, "skills table and skill page", func(text string) []string {
		s := &curatorv1.Skill{Name: text, Description: text, State: skills.StateActive, Eligible: true, Needed: true, Uses: 2}
		p := &page{kit: kit, named: map[string]*curatorv1.Skill{text: s}}
		cells, detail := skillRow(s, look)
		lines := append(cells, detail...)
		for _, act := range p.skillActs(text) {
			lines = append(append(lines, act.title, act.about), act.lines...)
		}
		return append(lines, p.skillView(text).Title(), archiving(s).Text, archiving(&curatorv1.Skill{Name: text}).Text)
	})
	drawsSafely(t, "changes, cleanup, and search results", func(text string) []string {
		c := &curatorv1.Change{Id: "c1", When: at, Actor: text, Action: text, Skill: text, Into: text, Before: 1, After: 2}
		lines := append(changeRow(c), changeDetail(c), takingBack(c).Text)
		for _, fact := range changeFacts(c) {
			lines = append(lines, fact.Label+": "+fact.Value)
		}
		for _, row := range pruned([]string{text, text}) {
			lines = append(lines, row...)
		}
		for _, found := range statePages(&curatorv1.StateResponse{Skills: []*curatorv1.Skill{{Name: text, Description: "text"}}}) {
			lines = append(lines, found.Title)
		}
		return lines
	})
	drawsSafely(t, "snapshots list and snapshot page", func(text string) []string {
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
