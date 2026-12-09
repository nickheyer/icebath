package app

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	teamspipelinev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1"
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

// TestScreensDrawStoredTextSafely gives the Teams meetings screen text from its service with an escape sequence, a carriage return, a bidi
// override and a TAG character in it, draws it, and checks that none of them reaches the drawn text: the status page with its settings,
// subscriptions, meetings, problems and warnings, a meeting's summary page, and the page with a command's answer.
func TestScreensDrawStoredTextSafely(t *testing.T) {
	kit := &tui.Kit{Env: &cards.Env{Theme: theme.Plain(), Keys: keys.Default(), Ctx: t.Context()}}
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	drawsSafely(t, "the status page", func(text string) []string {
		jobs := []*teamspipelinev1.Job{{Status: text, Title: text, Updated: at}, {Status: "failed", Title: text, Updated: at},
			{Status: "retry_scheduled", Title: text, Tries: 2, Updated: at}}
		p := &page{kit: kit, loaded: true, jobs: jobs, standing: &teamspipelinev1.Standing{Enabled: true, From: text, Client: text, Tenant: text,
			Notify: text, Resources: []string{text}, Deliver: text,
			Subscriptions: []*teamspipelinev1.Subscription{{Id: text, Resource: text, Status: text, Expires: at}}}}
		lines := p.view(120)
		p.standing = &teamspipelinev1.Standing{Enabled: true, Problems: []string{text}, Warnings: []string{text}}
		return append(lines, p.view(120)...)
	})
	drawsSafely(t, "a meeting's summary page", func(text string) []string {
		said := (&page{kit: kit}).text(text, summaryLines(&teamspipelinev1.Job{Summary: text + "\n" + text, Delivered: []string{text}}))
		return []string{said.Title(), said.View(120, 40)}
	})
	drawsSafely(t, "the page with a command's answer", func(text string) []string {
		said := (&page{kit: kit}).text("/teams-pipeline "+text, strings.Split(text+"\n"+text, "\n"))
		return []string{said.Title(), said.View(120, 40)}
	})
}
