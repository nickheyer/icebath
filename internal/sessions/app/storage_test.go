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

// streamed is a session service whose maintenance tasks and restores send each of its lines, the last one ending the stream as end says:
// done, failed or unneeded. A restore sends each line as a status first.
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

// served returns a client of the session service in this process
func served(handler sessionsv1connect.SessionServiceHandler) sessionsv1connect.SessionServiceClient {
	services := connect.NewServer()
	sessionsv1connect.RegisterSessionServiceHandler(services, handler)
	return sessionsv1connect.NewSessionServiceClient(connect.NewClient(connectinprocess.New(services)))
}

// jobPage is a job page that keeps every line, status and markdown text a job writes, in order
type jobPage struct{ said []string }

func (p *jobPage) Line(text string, _ tui.Tone)      { p.said = append(p.said, text) }
func (p *jobPage) Status(text string)                { p.said = append(p.said, text) }
func (p *jobPage) Table([]render.Column, [][]string) {}
func (p *jobPage) Markdown(text string)              { p.said = append(p.said, text) }
func (p *jobPage) Facts([]render.Fact)               {}

// windowKit returns the kit of a window built the way the app builds it, in the plain look, so a screen that asks the kit who runs a
// session finds the state every kit copy shares. The window hands its kit to a screen that follows a setting whose value it knows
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
		t.Fatalf("the window does not build: %v", err)
	}
	if kit == nil {
		t.Fatal("the window handed its kit to no screen")
	}
	kit.Env.Theme = theme.Plain()
	return kit
}

// TestScreensDrawStoredTextSafely gives each sessions screen stored text with an escape sequence, a carriage return, a bidi override and
// a TAG character in it, draws it, and checks that none of them reaches the drawn text: the insights page with its source picker, the
// search rows and match details, the conversations another agent kept, the storage facts and the rows of a delete or archive, the lines
// of a maintenance task and of a restore, and the question asked while other icebaths hold the store.
func TestScreensDrawStoredTextSafely(t *testing.T) {
	kit := windowKit(t)
	at := timestamppb.New(time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC))
	drawsSafely(t, "the insights page", func(text string) []string {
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
		// A source the span no longer has stays in the picker by the name the user picked
		for _, choice := range (&insightsPage{kit: kit, place: text}).places() {
			lines = append(lines, choice.Title)
		}
		return lines
	})
	drawsSafely(t, "the search rows and match details", func(text string) []string {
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
	drawsSafely(t, "the conversations another agent kept", func(text string) []string {
		var lines []string
		for _, choice := range importChoices([]*sessionsv1.Importable{
			{Path: "/agent/" + text + ".jsonl", Title: text, Directory: "/work/" + text, Modified: at, Messages: 3},
			{Path: "/agent/" + text + ".jsonl", Modified: at, Messages: 1},
		}) {
			lines = append(lines, choice.Title, choice.Detail)
		}
		return lines
	})
	drawsSafely(t, "the storage facts and the sessions a delete or archive takes", func(text string) []string {
		s := &storage{kit: kit, stats: &sessionsv1.StatsResponse{Sources: []*sessionsv1.SourceCount{{Source: text, Sessions: 2}},
			Path: "/data/" + text, JournalMode: text}}
		var lines []string
		for _, fact := range s.storeFacts() {
			lines = append(lines, fact.Label+": "+fact.Value)
		}
		return append(lines, sessionRow(&sessionsv1.Session{Source: text, Title: text, Updated: at}, kit.Env.Theme)...)
	})
	for _, end := range []string{"done", "failed", "unneeded"} {
		drawsSafely(t, "the lines of a maintenance task that ends "+end, func(text string) []string {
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
		drawsSafely(t, "the lines of a restore that ends "+end, func(text string) []string {
			s := &storage{kit: kit, service: served(&streamed{lines: []string{text, text}, end: end})}
			out := &jobPage{}
			if outcome := s.restore(&sessionsv1.RestoreRequest{}, out); outcome.Err != nil {
				out.said = append(out.said, outcome.Err.Error())
			}
			return out.said
		})
	}
	for _, end := range []string{"done", "failed"} {
		drawsSafely(t, "the lines of an export that ends "+end, func(text string) []string {
			s := &storage{kit: kit, service: served(&streamed{lines: []string{text, text}, end: end})}
			out := &jobPage{}
			if outcome := s.save(&sessionsv1.SaveRequest{}, out); outcome.Err != nil {
				out.said = append(out.said, outcome.Err.Error())
			}
			return out.said
		})
	}
	// A line with nothing to draw adds no row to the job page of an export, where the raw line was once taken for a line with words
	blank := &jobPage{}
	hidden := &storage{kit: kit, service: served(&streamed{lines: []string{"\x1b[31m\x1b]0;x\x07", "saved"}, end: "done"})}
	if outcome := hidden.save(&sessionsv1.SaveRequest{}, blank); outcome.Err != nil || len(blank.said) != 1 || blank.said[0] != "saved" {
		t.Errorf("an export line of only escape sequences drew %q, %v, want only the line with words", blank.said, outcome.Err)
	}
	drawsSafely(t, "the question while other icebaths hold the store", func(text string) []string {
		return []string{heldText(connect.NewError(connect.CodeAborted, text), "Delete anyway?")}
	})
}
