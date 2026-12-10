package app

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	botsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bots/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// hostile contains ANSI escapes, a carriage return, a bidi override, and a hidden TAG character; calm is the sanitized expected output.
const (
	hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\U0000202E\U000E0041"
	calm    = "Plan the\nrelease"
)

// colors matches ANSI SGR color sequences emitted by the theme.
var colors = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// drawsSafely verifies that rendered text matches calm without leaking escape sequences or control characters.
func drawsSafely(t *testing.T, site string, draw func(text string) []string) {
	t.Helper()
	got, want := strings.Join(draw(hostile), "\n"), strings.Join(draw(calm), "\n")
	if got != want {
		t.Errorf("%s rendered %q, want %q", site, got, want)
	}
	bare := colors.ReplaceAllString(got, "")
	if !strings.Contains(bare, "Plan the") || !strings.Contains(bare, "release") {
		t.Errorf("%s lost expected text: %q", site, bare)
	}
	if strings.ContainsFunc(bare, func(r rune) bool {
		return r == 0x1b || r == '\r' || r == 0x07 || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r >= 0xe0000 && r <= 0xe007f
	}) {
		t.Errorf("%s leaked unsafe control runes: %q", site, bare)
	}
}

// TestBotsDrawStoredTextSafely verifies that stored and peer-supplied text is sanitized across all Bots UI views.
func TestBotsDrawStoredTextSafely(t *testing.T) {
	kit := &tui.Kit{Env: &cards.Env{Theme: theme.Plain(), Ctx: t.Context()}}
	d := &desk{kit: kit}
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	message := func(text, status string) *botsv1.Message {
		return &botsv1.Message{Id: text, From: text, To: text, Text: text + "\n" + text, Reply: text + "\n" + text, Error: text,
			Status: status, Created: at}
	}
	drawsSafely(t, "roster", func(text string) []string {
		here := &botsv1.Bot{Handle: text, Name: text, Title: text, Role: text, Profile: text, Self: true, Teammate: true,
			Chat:     &botsv1.Chat{Messages: 2, Active: at},
			Newest:   &botsv1.Chat{Title: text, Preview: text, Session: text, Active: at},
			Standing: &botsv1.Standing{Queued: 1, Running: 1, Working: text, Last: message(text, settled)}}
		peer := &botsv1.Bot{Handle: text, Name: text, Role: text, Peer: text}
		untitled := &botsv1.Bot{Handle: text, Newest: &botsv1.Chat{Preview: text, Active: at}}
		l := &lobby{d: d, bots: []*botsv1.Bot{here, peer, untitled}}
		var lines []string
		for _, row := range l.made() {
			lines = append(lines, row...)
		}
		for _, bot := range l.bots {
			lines = append(append(lines, l.group(bot)), l.detail(bot)...)
			for _, fact := range l.facts(bot) {
				lines = append(lines, fact.Label, fact.Value)
			}
		}
		return append(lines, l.answered(render.NewMarkdown(), text+"\n\n"+text, 120)...)
	})
	drawsSafely(t, "bot page", func(text string) []string {
		p := &page{d: d, messages: []*botsv1.Message{message(text, settled), message(text, failed), {Id: "m3", From: text, To: text,
			Error: text, Status: refused, Created: at}}}
		var lines []string
		for _, row := range p.made() {
			lines = append(lines, row...)
		}
		for _, sent := range p.messages {
			lines = append(lines, p.detail(sent)...)
		}
		return lines
	})
}
