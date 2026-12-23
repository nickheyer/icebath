package export

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// checkedAt is a timestamp within the import trust window.
var checkedAt = timestamppb.New(time.Unix(1_700_000_000, 0))

// importProblems extracts the ImportErrors detail from an invalid-argument error.
func importProblems(t *testing.T, err error) []*sessionsv1.ImportProblem {
	t.Helper()
	refused, ok := errors.AsType[*connect.Error](err)
	if !ok || refused.Code() != connect.CodeInvalidArgument {
		t.Fatalf("err = %v, want CodeInvalidArgument", err)
	}
	details := refused.Details()
	if len(details) != 1 {
		t.Fatalf("err %v has %d details, want 1", err, len(details))
	}
	message, err := connectproto.UnmarshalErrorDetail(details[0])
	if err != nil {
		t.Fatal(err)
	}
	held, ok := message.(*sessionsv1.ImportErrors)
	if !ok {
		t.Fatalf("detail type = %T, want *sessionsv1.ImportErrors", message)
	}
	return held.GetProblems()
}

// Verify that Check rejects batches larger than ImportMaxSessions before checking individual entries.
func TestCheckRefusesMoreSessionsThanOneImportTakes(t *testing.T) {
	transcripts := make([]*sessionsv1.Transcript, sessions.ImportMaxSessions+1)
	for i := range transcripts {
		transcripts[i] = &sessionsv1.Transcript{Session: &sessionsv1.Session{Source: "cli"}}
	}
	err := Check(transcripts)
	refused, ok := errors.AsType[*connect.Error](err)
	if !ok || refused.Code() != connect.CodeInvalidArgument || len(refused.Details()) != 0 || !strings.Contains(err.Error(), "500") {
		t.Fatalf("import of 501 sessions: err = %v", err)
	}
	if err := Check(transcripts[:sessions.ImportMaxSessions]); err != nil {
		t.Fatalf("import of 500 sessions: err = %v", err)
	}
}

// Verify that Check reports every invalid transcript by index and ID, omits synthetic IDs,
// allows unknown title sources, and includes the single-session error directly in the message.
func TestCheckNamesEveryRefusedTranscript(t *testing.T) {
	transcripts := []*sessionsv1.Transcript{
		{Session: &sessionsv1.Session{Id: "good", Source: "cli", Created: checkedAt}},
		{Session: &sessionsv1.Session{Id: "nan", Source: "cli", Usage: &sessionsv1.Usage{EstimatedCost: math.NaN()}}},
		{Session: &sessionsv1.Session{Source: "cli"}, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER,
			Time: timestamppb.New(time.Unix(5_000_000_000, 0))}}},
		{Session: &sessionsv1.Session{Id: "titled", Source: "cli", Title: "t", TitleSource: "robot"}},
		{Session: &sessionsv1.Session{Id: "role", Source: "cli"}, Messages: []*sessionsv1.Message{{Text: "x"}}},
		{Session: &sessionsv1.Session{Id: "good", Source: "cli"}},
	}
	problems := importProblems(t, Check(transcripts))
	want := []struct {
		index       int32
		id, mention string
	}{{1, "nan", "session.estimated_cost_usd"}, {2, "", "session.messages[0].timestamp"}, {4, "role", "session.messages[0].role"},
		{5, "good", "Duplicate session id"}}
	if len(problems) != len(want) {
		t.Fatalf("problems = %v", problems)
	}
	for i, w := range want {
		if p := problems[i]; p.GetIndex() != w.index || p.GetSessionId() != w.id || !strings.Contains(p.GetError(), w.mention) {
			t.Errorf("problem[%d] = %v, want index %d, id %q, substring %q", i, p, w.index, w.id, w.mention)
		}
	}
	err := Check(transcripts[:2])
	if problems := importProblems(t, err); len(problems) != 1 || !strings.Contains(err.Error(), "session nan") ||
		!strings.Contains(err.Error(), "session.estimated_cost_usd") {
		t.Errorf("single invalid transcript err = %v", err)
	}
	if err := Check(transcripts[:1]); err != nil {
		t.Errorf("valid transcript failed: %v", err)
	}
}

// Verify that timestamps beyond int64 nanosecond bounds (year 2600) are rejected rather than overflowing into the trust window.
func TestCheckRefusesATimePastTheNanosecondRange(t *testing.T) {
	far := timestamppb.New(time.Date(2600, time.March, 1, 0, 0, 0, 0, time.UTC))
	for _, c := range []struct {
		given   *sessionsv1.Transcript
		mention string
	}{
		{&sessionsv1.Transcript{Session: &sessionsv1.Session{Id: "far", Source: "cli", Created: checkedAt},
			Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "hi", Time: far}}}, "session.messages[0].timestamp"},
		{&sessionsv1.Transcript{Session: &sessionsv1.Session{Id: "far", Source: "cli", Created: far}}, "session.started_at"},
	} {
		problems := importProblems(t, Check([]*sessionsv1.Transcript{c.given}))
		if len(problems) != 1 || problems[0].GetSessionId() != "far" || !strings.Contains(problems[0].GetError(), c.mention) {
			t.Errorf("year-2600 timestamp problems = %v, want 1 problem for far mentioning %s", problems, c.mention)
		}
	}
	// Ensure seconds() also serializes year-2600 timestamps outside the trust window.
	if got := seconds(far); got != float64(far.GetSeconds()) || sessions.Trusted(got.(float64)) {
		t.Errorf("seconds(year 2600) = %v, want %d outside trust window", got, far.GetSeconds())
	}
}

// Verify that payload produces the same object as JSONL minus timings.
func TestPayloadIsTheBackupLine(t *testing.T) {
	given := &sessionsv1.Transcript{Session: &sessionsv1.Session{Id: "s", Source: "cli", Created: checkedAt, Usage: &sessionsv1.Usage{Input: 3}},
		Tools: []string{"read"}, Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "hi", Time: checkedAt,
			Carriers: map[string][]byte{"k": {1, 2}}, Media: []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{3}}},
			ToolCalls: []*sessionsv1.ToolCall{{Id: "c", Name: "f", Arguments: "{}", Uid: "u"}}}}}
	data, err := JSONL([]*sessionsv1.Transcript{given})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := jsonx.DecodeLoose(data)
	if err != nil {
		t.Fatal(err)
	}
	line, _ := decoded.(*jsonx.Object)
	line.Delete("timings")
	if entry := payload(given); !jsonx.Equal(entry, line) {
		t.Errorf("payload differs from backup line:\n%s\n%s", jsonText(entry), jsonText(line))
	}
}
