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

// hostile contains escape sequences, a carriage return, a bidi override, and a hidden TAG character.
// calm contains the expected sanitized output after terminal filtering.
const (
	hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\U0000202E\U000E0041"
	calm    = "Plan the\nrelease"
)

// colors matches ANSI color sequences emitted by themes.
var colors = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// drawsSafely verifies that draw(hostile) matches draw(calm) and strips all control, bidi, and TAG characters.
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
		t.Errorf("%s rendered unsafe characters: %q", site, bare)
	}
}

// TestMCPDrawsServerTextSafely verifies that MCP server views strip terminal escapes, bidi controls, and TAG characters.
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
			t.Fatal("manageResult returned nil")
		}
		lines := append([]string{manageLine(call), shown.Head}, shown.Rows...)
		mark, line := targetLine(text, "failed", text, 0, look)
		return append(lines, mark, line)
	})
}

// TestConnectionWordsFollowTheirStates verifies that connection rows, tool lines and headers say states, actions and how an operation
// settled in words, with the raw value otherwise, that only connected, skipped and not connected targets stop waiting, and that value
// names must be variable names.
func TestConnectionWordsFollowTheirStates(t *testing.T) {
	look := theme.Plain()
	for state, want := range map[string]string{"pending": "srv · Waiting for you", "initiated": "srv · Connecting", "queued": "srv · queued"} {
		if _, line := targetLine("srv", state, "", 0, look); line != want {
			t.Errorf("targetLine(%s) = %q, want %q", state, line, want)
		}
	}
	for action, want := range map[string]string{"authorize": "Sign in to github, linear", "pause": "pause github, linear"} {
		call := toolsapp.Call{Arguments: `{"action":"` + action + `","connectors":["github",{"name":"linear"}]}`}
		if got := manageLine(call); got != want {
			t.Errorf("manageLine(%s) = %q, want %q", action, got, want)
		}
	}
	shown := manageResult(toolsapp.Call{Result: `{"settled_by":"deadline","targets":[{"name":"a","state":"connected"}]}`}, 80, look)
	if shown == nil || shown.Head != "1 of 1 connected, then time ran out" {
		t.Errorf("manageResult head = %+v, want 1 of 1 connected, then time ran out", shown)
	}
	waiting := &mcpv1.Operation{Targets: []*mcpv1.Target{{Name: "a", State: "connected"}, {Name: "b", State: "skipped"}, {Name: "c", State: "pending"}}}
	if got := active(waiting); got.GetName() != "c" {
		t.Errorf("active target = %v, want the pending c", got)
	}
	settled := &mcpv1.Operation{Targets: []*mcpv1.Target{{Name: "a", State: "connected"}, {Name: "b", State: "not_connected"}}}
	if got := active(settled); got != nil {
		t.Errorf("active(settled operation) = %v, want nil", got)
	}
	broken := &mcpv1.Operation{Targets: []*mcpv1.Target{{Name: "a", State: "connected", DiscoveryError: "no tools"}}}
	if got := active(broken); got.GetName() != "a" {
		t.Errorf("active target = %v, want a with its discovery error", got)
	}
	for name, want := range map[string]bool{"API_KEY_2": true, "_token": true, "2KEY": false, "has-dash": false} {
		if got := valueName().MatchString(name); got != want {
			t.Errorf("value name %q accepted = %v, want %v", name, got, want)
		}
	}
}
