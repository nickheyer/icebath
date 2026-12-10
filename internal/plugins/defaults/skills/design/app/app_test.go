package app

import (
	"regexp"
	"strings"
	"testing"

	designv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/design/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// hostile contains ANSI escape sequences, a carriage return, a bidi override, and a hidden TAG character.
// calm is the expected sanitized text.
const (
	hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\U0000202E\U000E0041"
	calm    = "Plan the\nrelease"
)

// colors matches ANSI color sequences emitted by the theme.
var colors = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// drawsSafely verifies that draw sanitizes hostile text to match calm without dropping words or leaking control characters.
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
		t.Errorf("%s leaked control characters: %q", site, bare)
	}
}

// TestScreensDrawStoredTextSafely verifies that the Design skills screen sanitizes service strings across pack rows, engine details,
// trailers, and output pages.
func TestScreensDrawStoredTextSafely(t *testing.T) {
	kit := &tui.Kit{Env: &cards.Env{Theme: theme.Plain(), Keys: keys.Default(), Ctx: t.Context()}}
	drawsSafely(t, "pack row, detail, and facts", func(text string) []string {
		pack := &designv1.Pack{Name: "hallmark", Title: text, About: text, Author: text, License: text, Homepage: text, Skills: []string{text}}
		p := &page{kit: kit, loaded: true, status: &designv1.StatusResponse{Packs: []*designv1.Pack{pack}}}
		lines := append(p.cells(row{pack: pack}), p.detail(row{pack: pack})...)
		for _, fact := range packFacts(pack, text) {
			lines = append(lines, fact.Label+": "+fact.Value)
		}
		return lines
	})
	drawsSafely(t, "engine detail, facts, and trailer", func(text string) []string {
		p := &page{kit: kit, loaded: true, status: &designv1.StatusResponse{Folder: text, Tallies: []*designv1.Tally{{Said: text}},
			Engine: &designv1.Engine{Error: text, Pinned: text, Asset: text, Cache: text, Passed: []string{text, text}}}}
		lines := append(p.detail(row{engine: true}), p.trailer())
		for _, fact := range p.engineFacts() {
			lines = append(lines, fact.Label+": "+fact.Value)
		}
		p.status.Engine.Program = text
		for _, fact := range p.engineFacts() {
			lines = append(lines, fact.Label+": "+fact.Value)
		}
		return lines
	})
	drawsSafely(t, "command output page", func(text string) []string {
		said := (&page{kit: kit}).answered("/design "+text, text+"\n"+text)
		return []string{said.Title(), said.View(120, 40)}
	})
}
