package app

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/runner"
	runnerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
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

// TestRunsDrawStoredTextSafely gives the Runs and Services screens stored and remote text with an escape sequence, a carriage return, a
// bidi override and a TAG character in it, draws it, and checks that none of them reaches the drawn text: the run rows, the run details
// with each kind of delivery and the run's reply, the run facts with its delivery places and its earlier attempts, the delivery places a
// setting shows, the service rows, details and facts, and the health in the trailer.
func TestRunsDrawStoredTextSafely(t *testing.T) {
	kit := &tui.Kit{Env: &cards.Env{Theme: theme.Plain(), Ctx: t.Context()}}
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	drawsSafely(t, "the runs", func(text string) []string {
		r := &runs{kit: kit, places: Places{"mail": text}, attempts: map[string][]*runnerv1.Attempt{"run-1": {
			{Run: "run-1", Number: 2, Status: text, Claimed: at, Error: text}, {Run: "run-1", Number: 1, Status: text, Claimed: at}}}}
		ended := &runnerv1.Run{Id: "run-1", Title: text, Source: text, SourceTitle: text, State: runner.Done, Started: at, Ended: at,
			Attempt: 2, Deliver: "mail:" + text + "," + text, Failure: text, Reply: text + "\n" + text,
			Sent: []*runnerv1.Sending{
				{Id: "s1", Address: "mail:" + text, Unknown: true, Error: text},
				{Id: "s2", Address: text, Held: text},
				{Id: "s3", Address: "mail", Delivered: true, Tries: 2},
				{Id: "s4", Address: text, Next: at, Tries: 1, Error: text},
				{Id: "s5", Address: text, Tries: 3, Error: text},
			}}
		var lines []string
		for _, run := range []*runnerv1.Run{ended, {Id: "run-2", Source: text, State: runner.Waiting, Started: at},
			{Id: "run-3", SourceTitle: text, State: runner.Failed, Ended: at, Failure: text}} {
			lines = append(append(lines, r.cells(run)...), r.detail(run)...)
			for _, fact := range r.facts(run) {
				lines = append(lines, fact.Label, fact.Value)
			}
		}
		return append(lines, r.places.Said(text+", mail:"+text+", "+runner.Local))
	})
	drawsSafely(t, "the services", func(text string) []string {
		s := &services{kit: kit, well: &serverv1.HealthResponse{Well: true, Address: text}}
		row := &runnerv1.Service{Name: text, Title: text, About: text, Said: text, Unwell: text, Wanted: true, Held: true,
			Last: &runnerv1.End{At: at, Ran: durationpb.New(time.Minute), Kind: "failed", Cause: text}, Profiles: []string{text, "work"}}
		lines := append(s.cells(row), s.detail(row)...)
		for _, fact := range serviceFacts(row) {
			lines = append(lines, fact.Label, fact.Value)
		}
		return append(lines, s.status())
	})
}
