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

// TestBotsDrawStoredTextSafely gives the bots screens stored and remote text with an escape sequence, a carriage return, a bidi override
// and a TAG character in it, draws it, and checks that none of them reaches the drawn text: the roster rows, group headings, details and
// facts of a bot here and of a bot on a peer, the answer to a /bots command, and the message rows and details of a bot page.
func TestBotsDrawStoredTextSafely(t *testing.T) {
	kit := &tui.Kit{Env: &cards.Env{Theme: theme.Plain(), Ctx: t.Context()}}
	d := &desk{kit: kit}
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	message := func(text, status string) *botsv1.Message {
		return &botsv1.Message{Id: text, From: text, To: text, Text: text + "\n" + text, Reply: text + "\n" + text, Error: text,
			Status: status, Created: at}
	}
	drawsSafely(t, "the roster", func(text string) []string {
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
	drawsSafely(t, "a bot page", func(text string) []string {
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
