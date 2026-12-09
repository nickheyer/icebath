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

// TestPlainKeepsStoredTextSafe checks that stored text prints as one line with no escape sequence or control character, so a title or
// snippet cannot clear the screen, retitle the window or hide a line behind a carriage return.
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

// TestLostTextFollowsTheUpstreamPreview checks the start of a lost message against the upstream pending preview: escape sequences go,
// every character a terminal does not print becomes a space, the text fits on one line of at most 80 characters, and a cut text ends
// in three periods.
func TestLostTextFollowsTheUpstreamPreview(t *testing.T) {
	hostile := "\x1b]0;pwned\x07\x1b[2Jdeploy\rhidden\x08\u202e\u009b31m now " + strings.Repeat("x", 200)
	got := lostText(hostile)
	if want := "deploy hidden now " + strings.Repeat("x", 59) + "..."; got != want {
		t.Fatalf("the hostile message shows as %q, want %q", got, want)
	}
	if n := utf8.RuneCountInString(got); n != 80 {
		t.Fatalf("the hostile message shows in %d characters, want 80", n)
	}
	if strings.ContainsFunc(got, func(r rune) bool { return !unicode.IsPrint(r) }) {
		t.Fatalf("the hostile message shows unprintable characters: %q", got)
	}
	for in, want := range map[string]string{
		"":                            "",
		"summarise the logs":          "summarise the logs",
		"one\n\ntwo\u00a0three\u200b": "one two three",
		strings.Repeat("y", 80):       strings.Repeat("y", 80),
	} {
		if got := lostText(in); got != want {
			t.Errorf("%q shows as %q, want %q", in, got, want)
		}
	}
}

// TestListingsShowStoredTextSafely checks the session words that listings and sentences print from stored fields.
func TestListingsShowStoredTextSafely(t *testing.T) {
	moved := &sessionsv1.Session{Id: "abc\x1b[2J", Title: "Plan\x1b]0;x\x07 the\rrelease", Source: "cli\x07", Surface: "telegram\x1b[1m",
		GitRoot: "/home/user/proj\x1b[31mect/"}
	if got := named(moved); got != "“Plan the release”" {
		t.Errorf("the session is named %q", got)
	}
	if got := source(moved); got != "telegram, started in cli" {
		t.Errorf("the source shows as %q", got)
	}
	if got := workspace(moved); got != "project" {
		t.Errorf("the project shows as %q", got)
	}
	untitled := &sessionsv1.Session{Id: "abc\x1b[2J", Source: "cli", Directory: `C:\work\site\`}
	if got := named(untitled); got != "abc" {
		t.Errorf("an untitled session is named %q", got)
	}
	if got := source(untitled); got != "cli" {
		t.Errorf("the source shows as %q", got)
	}
}

// hostileTitle is a stored title that hides a link target, colors the text, rings the bell, steps back over a letter, writes over
// its own start with a carriage return, sends an 8-bit escape and turns the rest of its row around with a bidi override
const hostileTitle = "\x1b]8;;https://evil.example\x07Fix\x1b]8;;\x07 the \x1b[31mparser\x1b[0m\x07\x08\rnow \u202espoof\u009b2J"

// hostileSession returns a stored session with the hostile title and escape sequences and control characters in its other fields
func hostileSession() *sessionsv1.Session {
	return &sessionsv1.Session{Id: "abc\x1b[2Jdef", Title: hostileTitle, Preview: "first\x1b]0;x\x07 message", Source: "cli\x07\r",
		Model: "vendor/\x1b[1mmodel-a", Messages: 3}
}

// dangerous reports whether printed text has the hidden link target, an escape sequence or a control character other than a tab or a line
// break
func dangerous(text string) bool {
	return strings.Contains(text, "evil.example") || strings.ContainsFunc(text, func(r rune) bool {
		return r < 0x20 && r != '\t' && r != '\n' || r >= 0x7f && r <= 0x9f
	})
}

// TestColumnWordsShowStoredTextSafely checks the column words both pickers share: every stored field comes out on one line with no
// escape sequence, link target or control character, and the words around them stay.
func TestColumnWordsShowStoredTextSafely(t *testing.T) {
	s := hostileSession()
	for _, c := range []struct{ column, shown string }{{"label", Label(s)}, {"title", Title(s)}, {"preview", Preview(s)}, {"source", From(s)},
		{"id", ID(s)}} {
		if dangerous(c.shown) || strings.Contains(c.shown, "\n") {
			t.Errorf("the %s shows as %q", c.column, c.shown)
		}
	}
	if got := Title(s); !strings.HasPrefix(got, "Fix the parser now ") || !strings.HasSuffix(got, "spoof") {
		t.Errorf("the title shows as %q", got)
	}
	if got := Label(s); got != Title(s) {
		t.Errorf("a titled session is labeled %q", got)
	}
	for _, c := range []struct{ shown, want string }{{Preview(s), "first message"}, {From(s), "cli"}, {ID(s), "abcdef"}} {
		if c.shown != c.want {
			t.Errorf("a stored field shows as %q, want %q", c.shown, c.want)
		}
	}
	blank := &sessionsv1.Session{Id: "\x1b[2J" + strings.Repeat("7", 30), Title: "\x1b[2J\x07", Preview: "\r\n"}
	if got := Label(blank); got != strings.Repeat("7", 18) {
		t.Errorf("a session with a blank title and preview is labeled %q", got)
	}
}

// TestPreviewRowShowsStoredTextSafely checks the prune and archive preview row: the model keeps the part after its last slash once its
// escape sequences are gone.
func TestPreviewRowShowsStoredTextSafely(t *testing.T) {
	s := hostileSession()
	if got, want := previewRow(s), []string{"abcdef", "", "cli", "model-a", "3", Title(s)}; !slices.Equal(got, want) {
		t.Errorf("the preview row is %q, want %q", got, want)
	}
}

// TestListsPrintStoredTextSafely checks what the numbered picker and the export dry run print for a hostile session.
func TestListsPrintStoredTextSafely(t *testing.T) {
	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	cmd.SetIn(strings.NewReader("q\n"))
	if id, shown := (numbered{}).Pick(cli.NewConsole(cmd), []*sessionsv1.Session{hostileSession()}, nil); id != "" || !shown {
		t.Fatalf("q picked %q and showed the list: %v", id, shown)
	}
	if printed := out.String(); dangerous(printed) || !strings.Contains(printed, "Fix the parser now") || !strings.Contains(printed, "cli") {
		t.Errorf("the numbered picker printed %q", printed)
	}
	out.Reset()
	(&run{cmd: cmd}).preview(&sessionsv1.SaveRequest{Session: "abc\x1b[2J"}, []*sessionsv1.Session{hostileSession()})
	if printed := out.String(); dangerous(printed) || !strings.Contains(printed, "the session “abc”") || !strings.Contains(printed, "abcdef") {
		t.Errorf("the export dry run printed %q", printed)
	}
}

// TestServiceFailuresPrintSafely checks that a failure from the session service, which can quote stored text, prints without escape
// sequences or control characters.
func TestServiceFailuresPrintSafely(t *testing.T) {
	failed := connect.NewError(connect.CodeNotFound, "no session \x1b]0;x\x07abc\x1b[2J here")
	if got := reason(t.Context(), failed).Error(); got != "no session abc here." {
		t.Errorf("the failure prints as %q", got)
	}
	busy := connect.NewError(connect.CodeAborted, "the store is busy\x07\x08")
	if got := refused(t.Context(), busy).Error(); got != "the store is busy\nTo delete them anyway at that risk, pass --force." {
		t.Errorf("a busy store prints as %q", got)
	}
}

// TestRowsDropBidiControls checks that a bidi embedding, override or isolate control in a stored field never reaches a row, where it
// would turn the columns after it around, and that the Unicode TAG characters, which a terminal never shows, go too.
func TestRowsDropBidiControls(t *testing.T) {
	if got := Title(hostileSession()); got != "Fix the parser now spoof" {
		t.Errorf("the title shows as %q", got)
	}
	if got := plain("\u2066isolated\u2069 \u202aembedded\u202c tag\U000E0041ged"); got != "isolated embedded tagged" {
		t.Errorf("the bidi controls and tags show as %q", got)
	}
}

// canned is the session service for the commands under test. Resolve finds the sessions it keeps and List gives them all, the report,
// refresh and stats calls give the answers it keeps, and every call that changes a session fails with failed.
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

// Prune previews the sessions it keeps as the matches of a dry run, and fails with failed when it is asked to delete them
func (s *canned) Prune(_ context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error) {
	if request.GetDryRun() {
		return &sessionsv1.PruneResponse{Sessions: s.sessions}, nil
	}
	return &sessionsv1.PruneResponse{}, s.failed
}

// execute runs the subcommand that add puts under a sessions command, with the words given and the service, and returns what it printed
// and its error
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

// hostileFailure is a failure from the session service that quotes stored text with a window title, a bell, a color and a carriage
// return in it
var hostileFailure = connect.NewError(connect.CodeInternal, "the store \x1b]0;pwned\x07failed\x07 on \x1b[31mabc\x1b[0m\r")

// TestCommandFailuresPrintSafely checks every command that turns a failure from the session service into its own error: the failure
// comes as one sentence without escape sequences or control characters, and stats keeps its advice in front of it.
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
		{addStats, []string{"stats"}, "icebath can't open your saved sessions. Run icebath sessions repair to fix them, which makes a backup " +
			"first.\n" + said},
	} {
		s := &canned{sessions: []*sessionsv1.Session{{Id: "abc"}}, failed: hostileFailure}
		if _, err := execute(t, s, c.add, c.words...); err == nil || err.Error() != c.want {
			t.Errorf("%s failed with %v, want %q", c.words[0], err, c.want)
		}
	}
}

// TestPinFailuresPrintSafely checks the lines pin prints for the sessions it could not pin: an id typed with escape sequences prints
// without them, a failure other than a missing session prints the reason the service gives, and the command fails at the end.
func TestPinFailuresPrintSafely(t *testing.T) {
	s := &canned{sessions: []*sessionsv1.Session{{Id: "abc"}}, failed: connect.NewError(connect.CodeAborted, "the store is busy \x1b[2J\x07")}
	out, err := execute(t, s, addPins, "pin", "\x1b]0;pwned\x07ghost\u202e", "abc")
	if want := "There is no session ghost. Run icebath sessions list to find its id.\nthe store is busy.\n"; out != want {
		t.Errorf("pin printed %q, want %q", out, want)
	}
	if want := "Some of those sessions were not pinned, as said above."; err == nil || err.Error() != want {
		t.Errorf("pin failed with %v, want %q", err, want)
	}
}

// TestStatsPrintStoredTextSafely checks that the profile, the file path and the journal mode the service reports print without escape
// sequences or control characters.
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

// TestStatsSaysTheStoreHealth checks the Health line stats prints for each health the service reports: damaged when this process latched
// the store or the probe found damage, unreadable with the kind of error made safe to print, no database file yet, good, and no line at
// all when the service sends no health.
func TestStatsSaysTheStoreHealth(t *testing.T) {
	damaged := "Damaged. Run icebath sessions repair to fix it, which makes a backup first."
	for _, c := range []struct {
		name   string
		health *sessionsv1.Probe
		want   string
	}{
		{"latched and found damaged", &sessionsv1.Probe{Status: "degraded", Detail: "corrupt", State: "corrupt"}, damaged},
		{"latched by an earlier read", &sessionsv1.Probe{Status: "ok", State: "corrupt"}, damaged},
		{"found damaged by the probe", &sessionsv1.Probe{Status: "degraded", Detail: "corrupt", State: "ok"}, damaged},
		{"unreadable", &sessionsv1.Probe{Status: "degraded", Detail: "SQLITE_BUSY\x1b[2J", State: "ok"}, "Can't be read right now, SQLITE_BUSY"},
		{"unreadable for no reason given", &sessionsv1.Probe{Status: "degraded", Detail: "\x1b]0;x\x07\r", State: "ok"}, "Can't be read right now"},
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
				t.Errorf("stats printed the health %q with no health reported", lines)
			case c.want != "" && (len(lines) != 1 || lines[0] != c.want):
				t.Errorf("stats printed the health %q, want %q, in %q", lines, c.want, out)
			}
		})
	}
}

// TestFailuresKeepTheirCause checks that a failure the commands word for the user still holds the failure from the session service under
// it, found the way the command line looks for a server that went away and for a refused password, so it can say so in place of the
// words, and that the words stay the ones the user reads.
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
		{addStats, []string{"stats"}, "icebath can't open your saved sessions. Run icebath sessions repair to fix them, which makes a backup " +
			"first.\ndial tcp 127.0.0.1:9: connect: connection refused."},
		{addPins, []string{"pin", "abc"}, "Some of those sessions were not pinned, as said above."},
	} {
		s := &canned{sessions: []*sessionsv1.Session{{Id: "abc"}}, failed: gone}
		_, err := execute(t, s, c.add, c.words...)
		if err == nil || err.Error() != c.want {
			t.Errorf("%s failed with %v, want %q", c.words[0], err, c.want)
		}
		if _, ok := errors.AsType[*net.OpError](err); !ok {
			t.Errorf("%s failed with %v, which holds no connection failure", c.words[0], err)
		}
		s.failed = locked
		_, err = execute(t, s, c.add, c.words...)
		if failure, ok := errors.AsType[*connect.Error](err); !ok || failure.Code() != connect.CodeUnauthenticated ||
			!strings.HasPrefix(failure.Message(), "HTTP status 401") {
			t.Errorf("%s failed with %v, which holds no refused password", c.words[0], err)
		}
	}
	busy := connect.NewError(connect.CodeAborted, "other processes hold the store\x1b[2J")
	s := &canned{sessions: []*sessionsv1.Session{{Id: "abc"}}, failed: busy}
	_, err := execute(t, s, addPrune, "prune", "--yes")
	if want := "other processes hold the store\nTo delete them anyway at that risk, pass --force."; err == nil || err.Error() != want {
		t.Errorf("a busy store failed the prune with %v, want %q", err, want)
	}
	if failure, ok := errors.AsType[*connect.Error](err); !ok || failure != busy {
		t.Errorf("a busy store failed the prune with %v, which does not hold the refusal", err)
	}
}

// TestJSONEscapesLikeUpstream checks the three --json outputs against the text upstream's json.dumps writes for the same values: every
// character past ASCII and DEL as a \u escape, a character past U+FFFF as two, other control characters escaped, no HTML escapes, the
// keys in upstream's order, null for a missing value, a float that keeps .0, an indent of two for pinned and repair-prompts, and a space
// after each comma and colon on the one line of refresh-prompts.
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
  "cleared": []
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
