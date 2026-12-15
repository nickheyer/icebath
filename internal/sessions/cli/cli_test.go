package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/cli"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
)

// Verify plain strips escape sequences and control characters into a single terminal-safe line.
func TestPlainKeepsStoredTextSafe(t *testing.T) {
	for in, want := range map[string]string{
		"":                                    "",
		"Fix the parser":                      "Fix the parser",
		"\x1b]0;pwned\x07\x1b[2Jtitle\rspoof": "title spoof",
		"two\nlines\tand a tab":               "two lines and a tab",
		"bell\x07 and \x00nul":                "bell and nul",
		"hello \u009b31m red\x07 >>>match<<<": "hello red >>>match<<<",
	} {
		if got := plain(in); got != want {
			t.Errorf("%q prints as %q, want %q", in, got, want)
		}
	}
}

// Verify lostText strips ANSI escapes, replaces unprintable runes with spaces, and truncates to 80 characters with "...".
func TestLostTextFollowsTheUpstreamPreview(t *testing.T) {
	hostile := "\x1b]0;pwned\x07\x1b[2Jdeploy\rhidden\x08\u202e\u009b31m now " + strings.Repeat("x", 200)
	got := lostText(hostile)
	if want := "deploy hidden now " + strings.Repeat("x", 59) + "..."; got != want {
		t.Fatalf("lostText(hostile) = %q, want %q", got, want)
	}
	if n := utf8.RuneCountInString(got); n != 80 {
		t.Fatalf("utf8.RuneCountInString(lostText(hostile)) = %d, want 80", n)
	}
	if strings.ContainsFunc(got, func(r rune) bool { return !unicode.IsPrint(r) }) {
		t.Fatalf("lostText(hostile) contains unprintable runes: %q", got)
	}
	for in, want := range map[string]string{
		"":                            "",
		"summarize the logs":          "summarize the logs",
		"one\n\ntwo\u00a0three\u200b": "one two three",
		strings.Repeat("y", 80):       strings.Repeat("y", 80),
	} {
		if got := lostText(in); got != want {
			t.Errorf("lostText(%q) = %q, want %q", in, got, want)
		}
	}
}

// Verify named, source, and workspace sanitize stored fields cleanly.
func TestListingsShowStoredTextSafely(t *testing.T) {
	moved := &sessionsv1.Session{Id: "abc\x1b[2J", Title: "Plan\x1b]0;x\x07 the\rrelease", Source: "cli\x07", Surface: "telegram\x1b[1m",
		GitRoot: "/home/user/proj\x1b[31mect/"}
	if got := named(moved); got != "“Plan the release”" {
		t.Errorf("named(moved) = %q", got)
	}
	if got := source(moved); got != "telegram, started in cli" {
		t.Errorf("source(moved) = %q", got)
	}
	if got := workspace(moved); got != "project" {
		t.Errorf("workspace(moved) = %q", got)
	}
	untitled := &sessionsv1.Session{Id: "abc\x1b[2J", Source: "cli", Directory: `C:\work\site\`}
	if got := named(untitled); got != "abc" {
		t.Errorf("named(untitled) = %q", got)
	}
	if got := source(untitled); got != "cli" {
		t.Errorf("source(untitled) = %q", got)
	}
}

// hostileTitle embeds a hidden hyperlink, ANSI colors, bell, backspace, carriage return, 8-bit CSI, and bidi override.
const hostileTitle = "\x1b]8;;https://evil.example\x07Fix\x1b]8;;\x07 the \x1b[31mparser\x1b[0m\x07\x08\rnow \u202espoof\u009b2J"

// hostileSession constructs a session containing escape sequences and control characters across fields.
func hostileSession() *sessionsv1.Session {
	return &sessionsv1.Session{Id: "abc\x1b[2Jdef", Title: hostileTitle, Preview: "first\x1b]0;x\x07 message", Source: "cli\x07\r",
		Model: "vendor/\x1b[1mmodel-a", Messages: 3}
}

// dangerous reports whether text retains hidden hyperlink targets, escape sequences, or unsafe control characters.
func dangerous(text string) bool {
	return strings.Contains(text, "evil.example") || strings.ContainsFunc(text, func(r rune) bool {
		return r < 0x20 && r != '\t' && r != '\n' || r >= 0x7f && r <= 0x9f
	})
}

// Verify picker column accessors strip escapes, link targets, and controls while preserving visible text.
func TestColumnWordsShowStoredTextSafely(t *testing.T) {
	s := hostileSession()
	for _, c := range []struct{ column, shown string }{{"label", Label(s)}, {"title", Title(s)}, {"preview", Preview(s)}, {"source", From(s)},
		{"id", ID(s)}} {
		if dangerous(c.shown) || strings.Contains(c.shown, "\n") {
			t.Errorf("%s = %q (unsafe output)", c.column, c.shown)
		}
	}
	if got := Title(s); !strings.HasPrefix(got, "Fix the parser now ") || !strings.HasSuffix(got, "spoof") {
		t.Errorf("Title() = %q", got)
	}
	if got := Label(s); got != Title(s) {
		t.Errorf("Label() = %q, want %q", got, Title(s))
	}
	for _, c := range []struct{ shown, want string }{{Preview(s), "first message"}, {From(s), "cli"}, {ID(s), "abcdef"}} {
		if c.shown != c.want {
			t.Errorf("got %q, want %q", c.shown, c.want)
		}
	}
	blank := &sessionsv1.Session{Id: "\x1b[2J" + strings.Repeat("7", 30), Title: "\x1b[2J\x07", Preview: "\r\n"}
	if got := Label(blank); got != strings.Repeat("7", 18) {
		t.Errorf("Label(blank) = %q", got)
	}
}

// Verify previewRow strips escapes and keeps only the model name after the last slash.
func TestPreviewRowShowsStoredTextSafely(t *testing.T) {
	s := hostileSession()
	if got, want := previewRow(s), []string{"abcdef", "", "cli", "model-a", "3", Title(s)}; !slices.Equal(got, want) {
		t.Errorf("previewRow() = %q, want %q", got, want)
	}
}

// Verify the numbered picker and export dry-run output sanitize hostile session fields.
func TestListsPrintStoredTextSafely(t *testing.T) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader("q\n"))
	if id, shown := (numbered{}).Pick(cli.NewConsole(cmd), []*sessionsv1.Session{hostileSession()}, nil); id != "" || !shown {
		t.Fatalf("Pick() = (%q, %v), want (\"\", true)", id, shown)
	}
	if printed := out.String(); dangerous(printed) || !strings.Contains(printed, "Fix the parser now") || !strings.Contains(printed, "cli") {
		t.Errorf("numbered picker output = %q", printed)
	}
	out.Reset()
	(&run{cmd: cmd}).preview(&sessionsv1.SaveRequest{Session: "abc\x1b[2J"}, []*sessionsv1.Session{hostileSession()})
	if printed := out.String(); dangerous(printed) || !strings.Contains(printed, "the session “abc”") || !strings.Contains(printed, "abcdef") {
		t.Errorf("export dry-run output = %q", printed)
	}
}

// Verify service error formatters sanitize embedded escape sequences and control characters.
func TestServiceFailuresPrintSafely(t *testing.T) {
	failed := connect.NewError(connect.CodeNotFound, "no session \x1b]0;x\x07abc\x1b[2J here")
	if got := reason(t.Context(), failed).Error(); got != "no session abc here." {
		t.Errorf("reason() = %q", got)
	}
	busy := connect.NewError(connect.CodeAborted, "the store is busy\x07\x08")
	if got := refused(t.Context(), busy).Error(); got != "the store is busy\nPass --force to delete them anyway." {
		t.Errorf("refused() = %q", got)
	}
}

// Verify Title and plain strip bidi embedding/override/isolate controls and Unicode TAG characters.
func TestRowsDropBidiControls(t *testing.T) {
	if got := Title(hostileSession()); got != "Fix the parser now spoof" {
		t.Errorf("Title() = %q", got)
	}
	if got := plain("\u2066isolated\u2069 \u202aembedded\u202c tag\U000E0041ged"); got != "isolated embedded tagged" {
		t.Errorf("plain() = %q", got)
	}
}

// canned is a mock SessionService returning fixed lists/responses and failing mutations with failed.
type canned struct {
	sessionsv1connect.SessionServiceClient
	sessions []*sessionsv1.Session
	report   *sessionsv1.RepairPromptsResponse
	refresh  *sessionsv1.RefreshPromptsResponse
	stats    *sessionsv1.StatsResponse
	failed   error
}

func (s *canned) List(context.Context, *sessionsv1.ListRequest) (*sessionsv1.ListResponse, error) {
	return &sessionsv1.ListResponse{Sessions: s.sessions}, nil
}

func (s *canned) Resolve(_ context.Context, request *sessionsv1.ResolveRequest) (*sessionsv1.ResolveResponse, error) {
	for _, session := range s.sessions {
		if session.GetId() == request.GetRef() {
			return &sessionsv1.ResolveResponse{Session: session}, nil
		}
	}
	return nil, connect.NewError(connect.CodeNotFound, "There is no such session.")
}

func (s *canned) Delete(context.Context, *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error) {
	return &sessionsv1.DeleteResponse{}, s.failed
}

func (s *canned) Rename(context.Context, *sessionsv1.RenameRequest) (*sessionsv1.RenameResponse, error) {
	return &sessionsv1.RenameResponse{}, s.failed
}

func (s *canned) Mark(context.Context, *sessionsv1.MarkRequest) (*sessionsv1.MarkResponse, error) {
	return &sessionsv1.MarkResponse{}, s.failed
}

func (s *canned) Lost(context.Context, *sessionsv1.LostRequest) (*sessionsv1.LostResponse, error) {
	return &sessionsv1.LostResponse{}, s.failed
}

func (s *canned) Stats(context.Context, *sessionsv1.StatsRequest) (*sessionsv1.StatsResponse, error) {
	return s.stats, s.failed
}

func (s *canned) RefreshPrompts(context.Context, *sessionsv1.RefreshPromptsRequest) (*sessionsv1.RefreshPromptsResponse, error) {
	return s.refresh, s.failed
}

func (s *canned) RepairPrompts(context.Context, *sessionsv1.RepairPromptsRequest) (*sessionsv1.RepairPromptsResponse, error) {
	return s.report, s.failed
}

// Prune returns stored sessions for dry runs and fails with s.failed otherwise.
func (s *canned) Prune(_ context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	if request.GetDryRun() {
		return &sessionsv1.PruneResponse{Sessions: s.sessions}, nil
	}
	return &sessionsv1.PruneResponse{}, s.failed
}

// execute runs a sessions subcommand against s and returns stdout output and any returned error.
func execute(t *testing.T, s *canned, add func(*cobra.Command, func(*cobra.Command) *run), words ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	parent := &cobra.Command{Use: "sessions", SilenceErrors: true, SilenceUsage: true}
	parent.SetOut(&out)
	parent.SetErr(io.Discard)
	parent.SetArgs(words)
	add(parent, func(cmd *cobra.Command) *run { return &run{cmd: cmd, service: s} })
	err := parent.ExecuteContext(t.Context())
	return out.String(), err
}

// hostileFailure simulates a service error containing terminal escape sequences and control characters.
var hostileFailure = connect.NewError(connect.CodeInternal, "the store \x1b]0;pwned\x07failed\x07 on \x1b[31mabc\x1b[0m\r")

// Verify subcommand error formatters return single sanitized sentences while stats prepends recovery advice.
func TestCommandFailuresPrintSafely(t *testing.T) {
	said := "the store failed on abc."
	for _, c := range []struct {
		add   func(*cobra.Command, func(*cobra.Command) *run)
		words []string
		want  string
	}{
		{addDelete, []string{"delete", "abc", "--yes"}, said},
		{addRename, []string{"rename", "abc", "New", "title"}, said},
		{addDiscard, []string{"discard", "abc"}, said},
		{addRefreshPrompts, []string{"refresh-prompts"}, said},
		{addStats, []string{"stats"}, "icebath cannot open your saved sessions. Run icebath sessions repair (which creates a backup first) to fix them.\n" + said},
	} {
		s := &canned{sessions: []*sessionsv1.Session{{Id: "abc"}}, failed: hostileFailure}
		if _, err := execute(t, s, c.add, c.words...); err == nil || err.Error() != c.want {
			t.Errorf("%s failed with %v, want %q", c.words[0], err, c.want)
		}
	}
}

// Verify pin prints sanitized errors per session ID and fails if any ID failed.
func TestPinFailuresPrintSafely(t *testing.T) {
	s := &canned{sessions: []*sessionsv1.Session{{Id: "abc"}}, failed: connect.NewError(connect.CodeAborted, "the store is busy \x1b[2J\x07")}
	out, err := execute(t, s, addPins, "pin", "\x1b]0;pwned\x07ghost\u202e", "abc")
	if want := "Session ghost not found. Run icebath sessions list to view existing sessions.\nthe store is busy.\n"; out != want {
		t.Errorf("pin printed %q, want %q", out, want)
	}
	if want := "Some sessions could not be pinned (see errors above)."; err == nil || err.Error() != want {
		t.Errorf("pin failed with %v, want %q", err, want)
	}
}

// Verify stats sanitizes profile name, database path, and journal mode.
func TestStatsPrintStoredTextSafely(t *testing.T) {
	s := &canned{stats: &sessionsv1.StatsResponse{Profile: "work\x1b]0;pwned\x07", Path: "/data/\x1b[2Jsessions.db\x07", JournalMode: "wal\r"}}
	out, err := execute(t, s, addStats, "stats")
	if err != nil {
		t.Fatal(err)
	}
	if dangerous(out) || !strings.Contains(out, "Saved sessions for work\n") || !strings.Contains(out, "/data/sessions.db") ||
		!strings.Contains(out, "wal") {
		t.Errorf("stats printed %q", out)
	}
}

// Verify the Health line in stats output across all probe states.
func TestStatsSaysTheStoreHealth(t *testing.T) {
	damaged := "Damaged. Run icebath sessions repair (creates a backup first) to fix it."
	for _, c := range []struct {
		name   string
		health *sessionsv1.Probe
		want   string
	}{
		{"latched and found damaged", &sessionsv1.Probe{Status: "degraded", Detail: "corrupt", State: "corrupt"}, damaged},
		{"latched by an earlier read", &sessionsv1.Probe{Status: "ok", State: "corrupt"}, damaged},
		{"found damaged by the probe", &sessionsv1.Probe{Status: "degraded", Detail: "corrupt", State: "ok"}, damaged},
		{"unreadable", &sessionsv1.Probe{Status: "degraded", Detail: "SQLITE_BUSY\x1b[2J", State: "ok"}, "Cannot be read right now: SQLITE_BUSY"},
		{"unreadable with no detail", &sessionsv1.Probe{Status: "degraded", Detail: "\x1b]0;x\x07\r", State: "ok"}, "Cannot be read right now"},
		{"no file yet", &sessionsv1.Probe{Status: "ok", Detail: "not initialized", State: "ok"}, "No database file yet"},
		{"healthy", &sessionsv1.Probe{Status: "ok", State: "ok"}, "Good"},
		{"not reported", nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := &canned{stats: &sessionsv1.StatsResponse{Profile: "work", Sessions: 2, Messages: 5, Health: c.health}}
			out, err := execute(t, s, addStats, "stats")
			if err != nil {
				t.Fatal(err)
			}
			if dangerous(out) {
				t.Errorf("stats printed %q", out)
			}
			var lines []string
			for line := range strings.Lines(out) {
				if after, ok := strings.CutPrefix(line, "Health:"); ok {
					lines = append(lines, strings.TrimSpace(after))
				}
			}
			switch {
			case c.want == "" && len(lines) > 0:
				t.Errorf("stats printed unexpected health %q", lines)
			case c.want != "" && (len(lines) != 1 || lines[0] != c.want):
				t.Errorf("stats printed health %q, want %q (output: %q)", lines, c.want, out)
			}
		})
	}
}

// Verify user-facing error wrappers preserve underlying transport, auth, and lock errors for inspection.
func TestFailuresKeepTheirCause(t *testing.T) {
	gone := connect.NewError(connect.CodeUnavailable, "dial tcp 127.0.0.1:9: connect: connection refused").WithCause(
		&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")})
	locked := connect.NewError(connect.CodeUnauthenticated, "HTTP status 401 Unauthorized")
	for _, c := range []struct {
		add   func(*cobra.Command, func(*cobra.Command) *run)
		words []string
		want  string
	}{
		{addDelete, []string{"delete", "abc", "--yes"}, "dial tcp 127.0.0.1:9: connect: connection refused."},
		{addRename, []string{"rename", "abc", "New", "title"}, "dial tcp 127.0.0.1:9: connect: connection refused."},
		{addDiscard, []string{"discard", "abc"}, "dial tcp 127.0.0.1:9: connect: connection refused."},
		{addRefreshPrompts, []string{"refresh-prompts"}, "dial tcp 127.0.0.1:9: connect: connection refused."},
		{addPrune, []string{"prune", "--yes"}, "dial tcp 127.0.0.1:9: connect: connection refused."},
		{addStats, []string{"stats"}, "icebath cannot open your saved sessions. Run icebath sessions repair (which creates a backup first) to fix them.\n" +
			"dial tcp 127.0.0.1:9: connect: connection refused."},
		{addPins, []string{"pin", "abc"}, "Some sessions could not be pinned (see errors above)."},
	} {
		s := &canned{sessions: []*sessionsv1.Session{{Id: "abc"}}, failed: gone}
		_, err := execute(t, s, c.add, c.words...)
		if err == nil || err.Error() != c.want {
			t.Errorf("%s failed with %v, want %q", c.words[0], err, c.want)
		}
		if _, ok := errors.AsType[*net.OpError](err); !ok {
			t.Errorf("%s error %v missing underlying *net.OpError", c.words[0], err)
		}
		s.failed = locked
		_, err = execute(t, s, c.add, c.words...)
		if failure, ok := errors.AsType[*connect.Error](err); !ok || failure.Code() != connect.CodeUnauthenticated ||
			!strings.HasPrefix(failure.Message(), "HTTP status 401") {
			t.Errorf("%s error %v missing underlying CodeUnauthenticated error", c.words[0], err)
		}
	}
	busy := connect.NewError(connect.CodeAborted, "other processes hold the store\x1b[2J")
	s := &canned{sessions: []*sessionsv1.Session{{Id: "abc"}}, failed: busy}
	_, err := execute(t, s, addPrune, "prune", "--yes")
	if want := "other processes hold the store\nPass --force to delete them anyway."; err == nil || err.Error() != want {
		t.Errorf("prune failed with %v, want %q", err, want)
	}
	if failure, ok := errors.AsType[*connect.Error](err); !ok || failure != busy {
		t.Errorf("prune error %v missing underlying CodeAborted error", err)
	}
}

// Verify --json commands escape non-ASCII and control characters, omit HTML escaping, preserve key order, and format floats/spacing cleanly.
func TestJSONEscapesLikeUpstream(t *testing.T) {
	s := &canned{sessions: []*sessionsv1.Session{
		{Id: "abc\u009b2J", Title: "Fix \u202ethe <parser> & \U0001F600\x1b]0;x\x07\x7f", Source: "cli", Updated: timestamppb.New(time.Unix(1733692800, 0)),
			Messages: 3},
		{Id: "def", Source: "telegram", Updated: timestamppb.New(time.Unix(1733692800, 500000000))},
		{Id: "ghi", Source: "cli"},
	}}
	pinned := `[
  {
    "id": "abc\u009b2J",
    "title": "Fix \u202ethe <parser> & \ud83d\ude00\u001b]0;x\u0007\u007f",
    "source": "cli",
    "last_active": 1733692800.0,
    "message_count": 3
  },
  {
    "id": "def",
    "title": null,
    "source": "telegram",
    "last_active": 1733692800.5,
    "message_count": 0
  },
  {
    "id": "ghi",
    "title": null,
    "source": "cli",
    "last_active": null,
    "message_count": 0
  }
]
`
	if out, err := execute(t, s, addPins, "pinned", "--json"); err != nil || out != pinned {
		t.Errorf("pinned --json printed %q and %v, want %q", out, err, pinned)
	}
	s.report = &sessionsv1.RepairPromptsResponse{Findings: []*sessionsv1.PromptFinding{{Id: "s\u0085one", PromptChars: 1200,
		Reason: "skill guidance missing"}}}
	report := `{
  "findings": [
    {
      "id": "s\u0085one",
      "prompt_chars": 1200,
      "reason": "skill guidance missing"
    }
  ],
  "unverifiable": [],
  "apply": false,
  "cleared": [],
  "held": []
}
`
	if out, err := execute(t, s, addRepairPrompts, "repair-prompts", "--json"); err != nil || out != report {
		t.Errorf("repair-prompts --json printed %q and %v, want %q", out, err, report)
	}
	for _, c := range []struct {
		refresh *sessionsv1.RefreshPromptsResponse
		want    string
	}{
		{&sessionsv1.RefreshPromptsResponse{SessionId: "abc\u2066\x7f", Sessions: 1, Epoch: 3}, `{"epoch": 3, "session_id": "abc\u2066\u007f", "sessions": 1}` + "\n"},
		{&sessionsv1.RefreshPromptsResponse{Sessions: 4, Epoch: 7}, `{"epoch": 7, "session_id": null, "sessions": 4}` + "\n"},
	} {
		s.refresh = c.refresh
		if out, err := execute(t, s, addRefreshPrompts, "refresh-prompts", "--json"); err != nil || out != c.want {
			t.Errorf("refresh-prompts --json printed %q and %v, want %q", out, err, c.want)
		}
	}
}

// An apply that held a session back prints it with the refusal and says how to rebuild its prompt, as text and as JSON.
func TestRepairPromptsPrintsWhatWasHeldBack(t *testing.T) {
	refusal := "The server runs this session for chat-a. Clone it to change it here."
	s := &canned{report: &sessionsv1.RepairPromptsResponse{
		Findings: []*sessionsv1.PromptFinding{{Id: "one", PromptChars: 10, Reason: "guidance missing"}, {Id: "two", PromptChars: 20, Reason: "guidance missing"}},
		Cleared:  []string{"one"},
		Held:     []*sessionsv1.PromptFinding{{Id: "two", PromptChars: 20, Reason: refusal}},
	}}
	var out bytes.Buffer
	parent := &cobra.Command{Use: "sessions", SilenceErrors: true, SilenceUsage: true}
	parent.SetOut(&out)
	parent.SetErr(io.Discard)
	parent.SetIn(strings.NewReader("y\n"))
	parent.SetArgs([]string{"repair-prompts", "--apply"})
	addRepairPrompts(parent, func(cmd *cobra.Command) *run { return &run{cmd: cmd, service: s} })
	if err := parent.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, said := range []string{"✓ Cleared 1 saved prompt.", "Skipped 1 saved prompt currently running in another window, process, or the server:",
		"  two: " + refusal, "Run icebath sessions refresh-prompts to rebuild prompts across the whole"} {
		if !strings.Contains(out.String(), said) {
			t.Errorf("repair-prompts --apply printed %q, want it to say %q", out.String(), said)
		}
	}
	printed, err := execute(t, s, addRepairPrompts, "repair-prompts", "--apply", "--json")
	if err != nil {
		t.Fatal(err)
	}
	if want := `"held": [
    {
      "id": "two",
      "prompt_chars": 20,
      "reason": "` + refusal + `"
    }
  ]`; !strings.Contains(printed, want) || !strings.Contains(printed, `"cleared": [
    "one"
  ]`) {
		t.Errorf("repair-prompts --apply --json printed %q, want one cleared and two held with its refusal", printed)
	}
}
