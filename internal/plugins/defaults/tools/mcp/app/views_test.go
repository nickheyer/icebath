package app

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	mcpv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// hostile is server text with a color and a window title escape sequence, a carriage return, a bidi override and a hidden TAG character
// in it. calm is the same words with the line break that the carriage return makes, which is what a screen draws in its place.
const (
	hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\U0000202E\U000E0041"
	calm    = "Plan the\nrelease"
)

// colors matches the color sequences a theme draws with, which are no part of the drawn text
var colors = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// drawsSafely checks one kind of site, where draw returns what the screen draws for the text: the hostile text draws exactly as the calm
// text does, its words stay, and no escape sequence, carriage return, bell, bidi control or TAG character reaches the drawn text.
func drawsSafely(t *testing.T, site string, draw func(text string) []string) {
	t.Helper()
	got, want := strings.Join(draw(hostile), "\n"), strings.Join(draw(calm), "\n")
	if got != want {
		t.Errorf("%s draws the text as %q, want %q", site, got, want)
	}
	bare := colors.ReplaceAllString(got, "")
	if !strings.Contains(bare, "Plan the") || !strings.Contains(bare, "release") {
		t.Errorf("%s lost the words: %q", site, bare)
	}
	if strings.ContainsFunc(bare, func(r rune) bool {
		return r == 0x1b || r == '\r' || r == 0x07 || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r >= 0xe0000 && r <= 0xe007f
	}) {
		t.Errorf("%s draws %q", site, bare)
	}
}

// TestMCPDrawsServerTextSafely gives the MCP screens text from a server, its settings and the agent with an escape sequence, a carriage
// return, a bidi override and a TAG character in it, draws it, and checks that none of them reaches the drawn text: the server rows,
// details, facts and states, the event subscriptions with their facts, and the connection tool's line and result, whose target lines the
// connection card draws too.
func TestMCPDrawsServerTextSafely(t *testing.T) {
	look := theme.Plain()
	kit := &tui.Kit{Env: &cards.Env{Theme: look, Ctx: t.Context()}}
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	encoded := func(value any) string {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	drawsSafely(t, "the servers screen", func(text string) []string {
		s := &servers{kit: kit}
		server := &mcpv1.Server{Name: text, Shown: text, Error: text, Url: text, Command: text, Args: []string{text, "--stdio"}, Included: true,
			Include: []string{text}, Missing: []string{text}, Extension: text, Sampling: map[string]int32{text: 2},
			Elicitation: map[string]int32{"form": 1}}
		needs := &mcpv1.Server{Name: text, Shown: "Needs values", Missing: []string{text, "TOKEN"}, Exclude: []string{text}}
		lines := append(s.cells(row{server: server}, nil), s.detail(server)...)
		lines = append(lines, state(server), state(needs), stateWord(server, look))
		for _, each := range []*mcpv1.Server{server, needs} {
			for _, fact := range serverFacts(each, look) {
				lines = append(lines, fact.Label, fact.Value)
			}
		}
		return lines
	})
	drawsSafely(t, "the event subscriptions", func(text string) []string {
		s := &subscriptions{kit: kit}
		sub := &mcpv1.EventSubscription{Event: text, Server: text, State: text, Instructions: text, Deliver: text, Arguments: text,
			Problem: text, Created: at}
		lines := append([]string{stateOf(sub, kit)}, s.facts(sub)...)
		return append(lines, s.allowed(&mcpv1.EventGrant{Event: text, Server: text, Deliver: text, ApprovedAt: at})...)
	})
	drawsSafely(t, "the connection tool and its targets", func(text string) []string {
		call := toolsapp.Call{Arguments: encoded(map[string]any{"action": text, "connectors": []any{text, map[string]any{"name": text}}}),
			Result: encoded(map[string]any{"targets": []map[string]any{
				{"name": text, "state": text, "detail": text, "connect_url": text, "discovery_error": text},
				{"name": text, "state": "connected", "tools": []string{"search"}},
			}})}
		shown := manageResult(call, 200, look)
		if shown == nil {
			t.Fatal("the connection tool shows nothing")
		}
		lines := append([]string{manageLine(call), shown.Head}, shown.Rows...)
		mark, line := targetLine(text, "failed", text, 0, look)
		return append(lines, mark, line)
	})
}
