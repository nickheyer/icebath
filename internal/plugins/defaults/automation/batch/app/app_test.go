package app

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	batchv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/batch/v1"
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

// TestScreensDrawStoredTextSafely gives the batches screen stored text with an escape sequence, a carriage return, a bidi override and a
// TAG character in it, draws it, and checks that none of them reaches the drawn text: a batch's row, details and facts and the question
// before it goes, the new batch form with its distributions and toolsets, a batch's rows with their errors and prompts, its statistics,
// its log and the distributions page.
func TestScreensDrawStoredTextSafely(t *testing.T) {
	look := theme.Plain()
	kit := &tui.Kit{Env: &cards.Env{Theme: look, Keys: keys.Default(), Ctx: t.Context()}}
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	drawsSafely(t, "a batch's row, details and facts", func(text string) []string {
		p := &page{kit: kit}
		var lines []string
		for _, b := range []*batchv1.Batch{
			{Options: &batchv1.Options{Name: text, Dataset: text, Distribution: text}, State: text, Reason: text, Compression: text,
				Trajectories: text, Compressed: "", Started: at, Usage: &batchv1.Usage{Input: 3}},
			{Options: &batchv1.Options{Name: text, Restricted: true, Toolsets: []string{text}}, State: "done", Trajectories: text, Compressed: text,
				Started: at, Ended: at},
		} {
			lines = append(append(lines, p.cells(b)...), detail(b, look)...)
			for _, fact := range batchFacts(b) {
				lines = append(lines, fact.Label+": "+fact.Value)
			}
		}
		return append(lines, removing(text).Text)
	})
	drawsSafely(t, "the new batch form", func(text string) []string {
		p := &page{kit: kit, listed: &batchv1.ListResponse{Distributions: []*batchv1.Distribution{{Name: "default", Description: text}, {Name: text}},
			Defaults: &batchv1.Options{Distribution: "gone " + text, Speed: text}}}
		var lines []string
		for _, fd := range p.startFields([]cards.Choice{{Value: "web", Label: text, Meaning: text}}) {
			lines = append(lines, drawnField(fd)...)
		}
		return lines
	})
	drawsSafely(t, "a batch's rows", func(text string) []string {
		row := &batchv1.Row{Index: 1, State: text, Error: text, Prompt: text, Partial: true, Toolsets: []string{text}, Started: at,
			Usage: &batchv1.Usage{Input: 1, Output: 2}}
		lines := append(rowCells(row, look), rowDetail(row, look)...)
		for _, fact := range rowFacts(row) {
			lines = append(lines, fact.Label+": "+fact.Value)
		}
		return lines
	})
	drawsSafely(t, "a batch's statistics, its log and the distributions", func(text string) []string {
		b := &batchv1.Batch{Done: 1, Total: 2}
		stats := &batchv1.Statistics{Tools: []*batchv1.ToolStat{{Name: text, Count: 2, Success: 1, Failure: 1, SuccessRate: 50}},
			DurationSeconds: 3, Usage: &batchv1.Usage{}}
		lines := append(statLines(b, stats, 120, look), logLines([]string{text, "row 2 " + text})...)
		return append(lines, distributionLines([]*batchv1.Distribution{{Name: text, Description: text, Own: true,
			Chances: []*batchv1.Chance{{Toolsets: text, Percent: 40}}}}, look)...)
	})
}

// TestLogLinesBreakAtCarriageReturns shows that a log line a carriage return splits shows both of its parts on their own lines, and that a
// log with no lines says so
func TestLogLinesBreakAtCarriageReturns(t *testing.T) {
	if got := logLines([]string{"first\rsecond\x1b[2K", "third"}); strings.Join(got, "|") != "first|second|third" {
		t.Errorf("the log shows %q", got)
	}
	if got := logLines(nil); len(got) != 1 || got[0] != "No log lines yet." {
		t.Errorf("an empty log shows %q", got)
	}
}
