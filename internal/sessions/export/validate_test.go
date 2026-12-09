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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// checkedAt is a time inside the trust window
var checkedAt = timestamppb.New(time.Unix(1_700_000_000, 0))

// importProblems returns the problems the ImportErrors detail of an import refusal carries
func importProblems(t *testing.T, err error) []*sessionsv1.ImportProblem {
	t.Helper()
	refused, ok := errors.AsType[*connect.Error](err)
	if !ok || refused.Code() != connect.CodeInvalidArgument {
		t.Fatalf("%v is no invalid argument error", err)
	}
	details := refused.Details()
	if len(details) != 1 {
		t.Fatalf("%v has %d details", err, len(details))
	}
	message, err := connectproto.UnmarshalErrorDetail(details[0])
	if err != nil {
		t.Fatal(err)
	}
	held, ok := message.(*sessionsv1.ImportErrors)
	if !ok {
		t.Fatalf("the detail is a %T", message)
	}
	return held.GetProblems()
}

// Check refuses an import of more than sessions.ImportMaxSessions transcripts before it checks any (upstream import_sessions)
func TestCheckRefusesMoreSessionsThanOneImportTakes(t *testing.T) {
	transcripts := make([]*sessionsv1.Transcript, sessions.ImportMaxSessions+1)
	for i := range transcripts {
		transcripts[i] = &sessionsv1.Transcript{Session: &sessionsv1.Session{Source: "cli"}}
	}
	err := Check(transcripts)
	refused, ok := errors.AsType[*connect.Error](err)
	if !ok || refused.Code() != connect.CodeInvalidArgument || len(refused.Details()) != 0 || !strings.Contains(err.Error(), "500") {
		t.Fatalf("the import of 501 sessions is refused with %v", err)
	}
	if err := Check(transcripts[:sessions.ImportMaxSessions]); err != nil {
		t.Fatalf("the import of 500 sessions is refused with %v", err)
	}
}

// Check names every refused transcript by its place and id, each with the sentence of its check: a cost that is no finite number, a time
// outside the trust window on a transcript without an id, which names no session because the store gives it its id, a role the store
// can't keep, and an id given twice. A title source outside the vocabulary passes, as upstream imports the title without its source. A
// lone refused transcript puts its problem in the message itself (upstream validate_import_payload and its callers' error list)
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
		{5, "good", "same id"}}
	if len(problems) != len(want) {
		t.Fatalf("the problems are %v", problems)
	}
	for i, w := range want {
		if p := problems[i]; p.GetIndex() != w.index || p.GetSessionId() != w.id || !strings.Contains(p.GetError(), w.mention) {
			t.Errorf("problem %d reads %v, want index %d, id %q and a mention of %q", i, p, w.index, w.id, w.mention)
		}
	}
	err := Check(transcripts[:2])
	if problems := importProblems(t, err); len(problems) != 1 || !strings.Contains(err.Error(), "session nan") ||
		!strings.Contains(err.Error(), "session.estimated_cost_usd") {
		t.Errorf("a lone refused transcript reads %v", err)
	}
	if err := Check(transcripts[:1]); err != nil {
		t.Errorf("a transcript that passes is refused with %v", err)
	}
}

// Check refuses a time past the range of a count of nanoseconds, which would wrap back into the trust window if it were counted that way:
// a message time and a start of the year 2600 are each refused under their own field (upstream imports.py, test_import_rules.py)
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
			t.Errorf("the time of 2600 is refused with %v, want one problem of far that mentions %s", problems, c.mention)
		}
	}
	// Written from its whole seconds, the time stays past the window in the backup line too
	if got := seconds(far); got != float64(far.GetSeconds()) || sessions.Trusted(got.(float64)) {
		t.Errorf("the time of 2600 is written as %v, want %d seconds and outside the trust window", got, far.GetSeconds())
	}
}

// The payload entry of a transcript is the object its JSONL backup line holds without the timings, so an import is checked as its
// backup would be checked on a restore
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
		t.Errorf("the payload entry differs from the backup line:\n%s\n%s", jsonText(entry), jsonText(line))
	}
}
