package app

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// hostile contains ANSI color/title escape sequences, a carriage return, a bidi override, and a hidden Unicode TAG character.
// calm represents the expected sanitized rendering after stripping controls and converting CR to LF.
const (
	hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\U0000202E\U000E0041"
	calm    = "Plan the\nrelease"
)

// colors matches ANSI SGR color sequences emitted by themes.
var colors = regexp.MustCompile(`\x1b\[[0-9;:]*m`)

// drawsSafely verifies that draw renders hostile identically to calm without leaking escape sequences, control characters, or bidi/TAG runes.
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
		t.Errorf("%s leaked unsafe control runes: %q", site, bare)
	}
}

// streamed is a test SessionServiceHandler that streams preset lines and terminates with end ("done", "failed", or "unneeded").
type streamed struct {
	sessionsv1connect.UnimplementedSessionServiceHandler
	lines []string
	end   string
}

func (s *streamed) Maintain(_ context.Context, _ *sessionsv1.MaintainRequest, stream sessionsv1connect.SessionServiceMaintainServerStream) error {
	for i, line := range s.lines {
		response := &sessionsv1.MaintainResponse{Line: line}
		if i == len(s.lines)-1 {
			response.Done, response.Failed, response.Unneeded = true, s.end == "failed", s.end == "unneeded"
		}
		if err := stream.Send(response); err != nil {
			return err
		}
	}
	return nil
}

func (s *streamed) Restore(_ context.Context, _ *sessionsv1.RestoreRequest, stream sessionsv1connect.SessionServiceRestoreServerStream) error {
	for i, line := range s.lines {
		if err := stream.Send(&sessionsv1.RestoreResponse{Status: line}); err != nil {
			return err
		}
		response := &sessionsv1.RestoreResponse{Line: line}
		if i == len(s.lines)-1 {
			response.Done, response.Failed = true, s.end == "failed"
		}
		if err := stream.Send(response); err != nil {
			return err
		}
	}
	return nil
}

func (s *streamed) Save(_ context.Context, _ *sessionsv1.SaveRequest, stream sessionsv1connect.SessionServiceSaveServerStream) error {
	for i, line := range s.lines {
		response := &sessionsv1.SaveResponse{Line: line, Tone: sessionsv1.Tone_TONE_GOOD}
		if i == len(s.lines)-1 {
			response.Done, response.Failed = true, s.end == "failed"
		}
		if err := stream.Send(response); err != nil {
			return err
		}
	}
	return nil
}

// served returns an in-process SessionServiceClient backed by handler.
func served(handler sessionsv1connect.SessionServiceHandler) sessionsv1connect.SessionServiceClient {
	services := connect.NewServer()
	sessionsv1connect.RegisterSessionServiceHandler(services, handler)
	return sessionsv1connect.NewSessionServiceClient(connect.NewClient(connectinprocess.New(services)))
}

// jobPage records all lines, statuses, and markdown emitted by a job in order.
type jobPage struct{ said []string }

func (p *jobPage) Line(text string, _ tui.Tone)      { p.said = append(p.said, text) }
func (p *jobPage) Status(text string)                { p.said = append(p.said, text) }
func (p *jobPage) Table([]render.Column, [][]string) {}
func (p *jobPage) Markdown(text string)              { p.said = append(p.said, text) }
func (p *jobPage) Facts([]render.Fact)               {}

// windowKit builds a test *tui.Kit using the Plain theme.
func windowKit(t *testing.T) *tui.Kit {
	t.Helper()
	var kit *tui.Kit
	probe := tui.Screen{ID: "probe", Follows: map[string]func(*tui.Kit, string) tea.Cmd{
		"probe.kit": func(k *tui.Kit, _ string) tea.Cmd {
			kit = k
			return nil
		},
	}}
	if _, err := tui.New(t.Context(), []tui.Screen{probe}, tui.Options{Settings: map[string]string{"probe.kit": ""}}); err != nil {
		t.Fatalf("tui.New failed: %v", err)
	}
	if kit == nil {
		t.Fatal("probe screen did not receive kit")
	}
	kit.Env.Theme = theme.Plain()
	return kit
}

// TestScreensDrawStoredTextSafely verifies that all session screens sanitize control sequences, CR, bidi overrides, and TAG characters
// in stored text across insights, search, imports, storage facts, maintenance/restore/export streams, and lock prompts.
func TestScreensDrawStoredTextSafely(t *testing.T) {
	kit := windowKit(t)
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	drawsSafely(t, "insights page", func(text string) []string {
		days := []*sessionsv1.Tally{{Name: text, Count: 1}}
		for range 40 {
			days = append(days, &sessionsv1.Tally{Name: "2026-03-04", Count: 1})
		}
		found := &sessionsv1.InsightsResponse{Days: 30, Profile: text, Source: text, Sessions: 2, Messages: 4, ActiveDays: 1, StoredMessages: 9,
			Models:      []*sessionsv1.ModelInsight{{Model: text, Provider: text, Tasks: []string{text}, Sessions: 1, Calls: 2, Input: 10}},
			Sources:     []*sessionsv1.Tally{{Name: text, Title: text, Count: 2}},
			Tools:       []*sessionsv1.Tally{{Name: text, Count: 3, Share: 100}},
			ToolResults: []*sessionsv1.Tally{{Name: text, Count: 2, Share: 100}},
			Directories: []*sessionsv1.Tally{{Name: text, Count: 2}},
			PerDay:      days,
			Longest:     &sessionsv1.Session{Id: text, Title: text, Messages: 4},
			Notable: []*sessionsv1.NotableSession{
				{Kind: insights.MostMessages, Value: 4, Session: &sessionsv1.Session{Id: text, Title: text, Created: at}},
				{Kind: insights.MostTokens, Value: 900, Session: &sessionsv1.Session{Id: text, Created: at}},
			},
			Skills: &sessionsv1.SkillsInsight{Loads: 1, Used: []*sessionsv1.SkillInsight{{Name: text, Loads: 1, Last: at, Trend: []int64{1, 2}}},
				Unused: []*sessionsv1.UnusedSkill{{Name: text}}, Read: true}}
		page := &insightsPage{kit: kit, found: found, place: text}
		lines := append(page.body(found, 110, kit.Env.Theme), page.title())
		for _, choice := range page.places() {
			lines = append(lines, choice.Title, choice.Detail)
		}
		// Retain active source filter in picker even if absent from current span.
		for _, choice := range (&insightsPage{kit: kit, place: text}).places() {
			lines = append(lines, choice.Title)
		}
		return lines
	})
	drawsSafely(t, "search rows and match details", func(text string) []string {
		s := &search{kit: kit, titles: map[string]string{text: text}, hits: []*sessionsv1.Hit{
			{SessionId: text, Title: text, Snippet: "before >>>" + text + "<<< after", Time: at},
			{SessionId: text, Role: sessionsv1.Role_ROLE_TOOL, ToolName: text, Snippet: text, Time: at},
			{SessionId: text, Role: sessionsv1.Role_ROLE_TOOL, ToolName: text + "x", Snippet: text, Time: at},
		}}
		var lines []string
		for _, row := range s.rows() {
			lines = append(lines, row...)
		}
		for _, hit := range s.hits {
			lines = append(lines, s.who(hit)+" in "+s.title(hit), Snippet(hit.GetSnippet(), kit.Env.Theme))
		}
		return lines
	})
	drawsSafely(t, "importable conversations", func(text string) []string {
		var lines []string
		for _, choice := range importChoices([]*sessionsv1.Importable{
			{Path: "/agent/" + text + ".jsonl", Title: text, Directory: "/work/" + text, Modified: at, Messages: 3},
			{Path: "/agent/" + text + ".jsonl", Modified: at, Messages: 1},
		}) {
			lines = append(lines, choice.Title, choice.Detail)
		}
		return lines
	})
	drawsSafely(t, "storage facts and session rows", func(text string) []string {
		s := &storage{kit: kit, stats: &sessionsv1.StatsResponse{Sources: []*sessionsv1.SourceCount{{Source: text, Sessions: 2}},
			Path: "/data/" + text, JournalMode: text}}
		var lines []string
		for _, fact := range s.storeFacts() {
			lines = append(lines, fact.Label+": "+fact.Value)
		}
		return append(lines, sessionRow(&sessionsv1.Session{Source: text, Title: text, Updated: at}, kit.Env.Theme)...)
	})
	for _, end := range []string{"done", "failed", "unneeded"} {
		drawsSafely(t, "maintenance task lines ("+end+")", func(text string) []string {
			s := &storage{kit: kit, service: served(&streamed{lines: []string{text, text}, end: end})}
			var lines []string
			outcome, _, _ := s.task(&sessionsv1.MaintainRequest{}, gathered(func(line string) { lines = append(lines, line) }))
			if outcome.Err != nil {
				lines = append(lines, outcome.Err.Error())
			}
			return append(lines, outcome.Note)
		})
	}
	for _, end := range []string{"done", "failed"} {
		drawsSafely(t, "restore lines ("+end+")", func(text string) []string {
			s := &storage{kit: kit, service: served(&streamed{lines: []string{text, text}, end: end})}
			out := &jobPage{}
			if outcome := s.restore(&sessionsv1.RestoreRequest{}, out); outcome.Err != nil {
				out.said = append(out.said, outcome.Err.Error())
			}
			return out.said
		})
	}
	for _, end := range []string{"done", "failed"} {
		drawsSafely(t, "export lines ("+end+")", func(text string) []string {
			s := &storage{kit: kit, service: served(&streamed{lines: []string{text, text}, end: end})}
			out := &jobPage{}
			if outcome := s.save(&sessionsv1.SaveRequest{}, out); outcome.Err != nil {
				out.said = append(out.said, outcome.Err.Error())
			}
			return out.said
		})
	}
	// Skip lines that become empty after stripping escape sequences.
	blank := &jobPage{}
	hidden := &storage{kit: kit, service: served(&streamed{lines: []string{"\x1b[31m\x1b]0;x\x07", "saved"}, end: "done"})}
	if outcome := hidden.save(&sessionsv1.SaveRequest{}, blank); outcome.Err != nil || len(blank.said) != 1 || blank.said[0] != "saved" {
		t.Errorf("escape-only export line produced %q, %v; want [saved]", blank.said, outcome.Err)
	}
	drawsSafely(t, "lock contention prompt", func(text string) []string {
		return []string{heldText(connect.NewError(connect.CodeAborted, text), "Delete anyway?")}
	})
}

// repairing is a test SessionServiceHandler answering every prompt repair with response.
type repairing struct {
	sessionsv1connect.UnimplementedSessionServiceHandler
	response *sessionsv1.RepairPromptsResponse
}

func (r *repairing) RepairPrompts(context.Context, *sessionsv1.RepairPromptsRequest) (*sessionsv1.RepairPromptsResponse, error) {
	return r.response, nil
}

// heldRepair answers a profile-wide repair that cleared a, whose prompt was missing guidance, and held back b, which the server runs.
func heldRepair(id, reason string) *sessionsv1.RepairPromptsResponse {
	return &sessionsv1.RepairPromptsResponse{
		Findings: []*sessionsv1.PromptFinding{{Id: id, Reason: reason}, {Id: "b", Reason: reason}},
		Cleared:  []string{id},
		Held:     []*sessionsv1.PromptFinding{{Id: "b", Reason: "The server runs this session for chat-a. Clone it to change it here."}},
	}
}

// Clearing prompts says which sessions were cleared and why, which were held back and who runs them, and how to rebuild the held ones.
func TestClearingPromptsSaysWhatWasHeldBackAndHowToRebuildIt(t *testing.T) {
	kit := windowKit(t)
	s := &storage{kit: kit, service: served(&repairing{response: heldRepair("a", "Missing guidance for configured tools: x")})}
	out := &jobPage{}
	outcome, held := s.clear(&sessionsv1.RepairPromptsRequest{Apply: true}, out)
	want := []string{
		"Cleared 1 system prompt. Each cleared session will rebuild its prompt on the next message.",
		"a: Missing guidance for configured tools: x.",
		"Skipped 1 session currently running in another window, process, or the server:",
		"b: The server runs this session for chat-a. Clone it to change it here.",
		heldRemedy,
	}
	if strings.Join(out.said, "\n") != strings.Join(want, "\n") {
		t.Errorf("clearing prompts wrote %q, want %q", out.said, want)
	}
	if !held || !outcome.Problems || outcome.Err != nil || outcome.Note != "Cleared 1 system prompt. 1 session held back." {
		t.Errorf("clearing prompts with a held session = %+v and held %v, want a warning naming both counts", outcome, held)
	}
	s = &storage{kit: kit, service: served(&repairing{response: &sessionsv1.RepairPromptsResponse{Cleared: []string{"a"}}})}
	if outcome, held := s.clear(&sessionsv1.RepairPromptsRequest{Apply: true}, &jobPage{}); held || outcome.Problems {
		t.Errorf("clearing prompts with nothing held = %+v and held %v, want no warning", outcome, held)
	}
	drawsSafely(t, "prompt repair lines", func(text string) []string {
		s := &storage{kit: kit, service: served(&repairing{response: heldRepair(text, text)})}
		out := &jobPage{}
		s.clear(&sessionsv1.RepairPromptsRequest{Apply: true}, out)
		return out.said
	})
}
