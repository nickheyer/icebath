package app

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/runner"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	runnerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// hostile contains ANSI escapes, a window title sequence, a carriage return, a bidi override, and a hidden TAG character.
// calm is the sanitized display equivalent.
const (
	hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\U0000202E\U000E0041"
	calm    = "Plan the\nrelease"
)

// colors matches ANSI SGR color sequences emitted by the theme.
var colors = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// drawsSafely verifies that rendering hostile matches calm and strips all terminal control, bidi, and TAG runes.
func drawsSafely(t *testing.T, site string, draw func(text string) []string) {
	t.Helper()
	got, want := strings.Join(draw(hostile), "\n"), strings.Join(draw(calm), "\n")
	if got != want {
		t.Errorf("%s rendered as %q, want %q", site, got, want)
	}
	bare := colors.ReplaceAllString(got, "")
	if !strings.Contains(bare, "Plan the") || !strings.Contains(bare, "release") {
		t.Errorf("%s dropped expected text: %q", site, bare)
	}
	if strings.ContainsFunc(bare, func(r rune) bool {
		return r == 0x1b || r == '\r' || r == 0x07 || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r >= 0xe0000 && r <= 0xe007f
	}) {
		t.Errorf("%s retained unsafe control characters: %q", site, bare)
	}
}

// TestRunsDrawStoredTextSafely verifies that the Runs and Services screens sanitize untrusted stored and remote strings across all rows,
// details, facts, delivery targets, and status lines.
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

// TestDeliverPickerMarksAndCompletesOnlyOneHeldAddress verifies that the delivery picker marks a held list of several addresses as typed
// rather than as the target its first address belongs to, and starts completing an address only from a single held address of the
// same target.
func TestDeliverPickerMarksAndCompletesOnlyOneHeldAddress(t *testing.T) {
	offered := []*configv1.Option{{Value: runner.FromOrigin}, {Value: runner.Local}, {Value: runner.All}, {Value: "telegram"},
		{Value: "room:"}, {Value: "telegram:100"}}
	for current, want := range map[string]string{
		"":                       "",
		runner.Local:             runner.Local,
		"telegram":               "telegram",
		"telegram:100":           "telegram:100",
		"telegram:200":           "typed",
		"room:5":                 "room:",
		"room:5,telegram:100":    "typed",
		"telegram:100, room:5":   "typed",
		"file:~/digest.md":       "typed",
		" room:5 , ":             "room:",
		"session:abc,room:5":     "typed",
		"room:5,room:6,session:": "typed",
	} {
		if got := marking(offered, current); got != want {
			t.Errorf("marking(%q) = %q, want %q", current, got, want)
		}
	}
	room := &runnerv1.Target{Kind: "room", Rest: "room id"}
	for current, want := range map[string]string{
		"":                   "",
		"room:5":             "5",
		"ROOM:5":             "5",
		"room:5,room:6":      "",
		"telegram:100":       "",
		"room":               "",
		"session:abc,room:5": "",
		"room:5:thread":      "5:thread",
	} {
		if got := restOf(room, current); got != want {
			t.Errorf("restOf(%q) = %q, want %q", current, got, want)
		}
	}
}
