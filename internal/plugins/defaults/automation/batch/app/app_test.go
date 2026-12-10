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

// hostile contains ANSI escapes, a carriage return, a bidi override, and a hidden TAG character.
// calm contains the expected sanitized text with the carriage return converted to a newline.
const (
	hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\U0000202E\U000E0041"
	calm    = "Plan the\nrelease"
)

// colors matches ANSI SGR color sequences emitted by themes.
var colors = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// drawsSafely verifies that hostile renders identically to calm and strips all control, bidi, and TAG characters.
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
		t.Errorf("%s emitted unsafe characters: %q", site, bare)
	}
}

// drawnField collects the rendered text for a form field, including its label, help, value, and choices.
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

// TestScreensDrawStoredTextSafely verifies that stored escape sequences, carriage returns, bidi overrides, and TAG characters
// are sanitized across batch list rows, details, forms, row views, statistics, logs, and distributions.
func TestScreensDrawStoredTextSafely(t *testing.T) {
	look := theme.Plain()
	kit := &tui.Kit{Env: &cards.Env{Theme: look, Keys: keys.Default(), Ctx: t.Context()}}
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	drawsSafely(t, "batch row, details, and facts", func(text string) []string {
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
	drawsSafely(t, "new batch form", func(text string) []string {
		p := &page{kit: kit, listed: &batchv1.ListResponse{Distributions: []*batchv1.Distribution{{Name: "default", Description: text}, {Name: text}},
			Defaults: &batchv1.Options{Distribution: "gone " + text, Speed: text}}}
		var lines []string
		for _, fd := range p.startFields([]cards.Choice{{Value: "web", Label: text, Meaning: text}}) {
			lines = append(lines, drawnField(fd)...)
		}
		return lines
	})
	drawsSafely(t, "batch rows", func(text string) []string {
		row := &batchv1.Row{Index: 1, State: text, Error: text, Prompt: text, Partial: true, Toolsets: []string{text}, Started: at,
			Usage: &batchv1.Usage{Input: 1, Output: 2}}
		lines := append(rowCells(row, look), rowDetail(row, look)...)
		for _, fact := range rowFacts(row) {
			lines = append(lines, fact.Label+": "+fact.Value)
		}
		return lines
	})
	drawsSafely(t, "batch statistics, log, and distributions", func(text string) []string {
		b := &batchv1.Batch{Done: 1, Total: 2}
		stats := &batchv1.Statistics{Tools: []*batchv1.ToolStat{{Name: text, Count: 2, Success: 1, Failure: 1, SuccessRate: 50}},
			DurationSeconds: 3, Usage: &batchv1.Usage{}}
		lines := append(statLines(b, stats, 120, look), logLines([]string{text, "row 2 " + text})...)
		return append(lines, distributionLines([]*batchv1.Distribution{{Name: text, Description: text, Own: true,
			Chances: []*batchv1.Chance{{Toolsets: text, Percent: 40}}}}, look)...)
	})
}

// TestLogLinesBreakAtCarriageReturns verifies that carriage returns split log lines and empty logs return a placeholder.
func TestLogLinesBreakAtCarriageReturns(t *testing.T) {
	if got := logLines([]string{"first\rsecond\x1b[2K", "third"}); strings.Join(got, "|") != "first|second|third" {
		t.Errorf("logLines returned %q", got)
	}
	if got := logLines(nil); len(got) != 1 || got[0] != "No log lines yet." {
		t.Errorf("empty logLines returned %q", got)
	}
}
