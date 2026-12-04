package incidents

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

var start = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func TestFailuresBecomeOneIncidentToldOnce(t *testing.T) {
	b := &Book{}
	first, fresh := b.Failed("job123456", "Provider returned 500 after 2.5s", "out/1.md", start, nil)
	if !fresh || first.State != Detected || first.Kind != "agent" || first.ID != "job123_"+first.Signature || first.Failures != 1 {
		t.Fatalf("first failure: %+v new %v", first, fresh)
	}
	if !first.Due(start, 6*time.Hour) {
		t.Fatal("a new incident is not told")
	}
	b.Told(first.ID, start)
	// The same failure, taking longer, is the same incident, not told again inside the gap
	again, fresh := b.Failed("job123456", "Provider returned 500 after 9 seconds", "out/2.md", start.Add(time.Hour), nil)
	if fresh || again != first || again.Failures != 2 || again.Since != 1 || again.Output != "out/2.md" {
		t.Fatalf("second failure %+v new %v", again, fresh)
	}
	if again.Due(start.Add(time.Hour), 6*time.Hour) {
		t.Fatal("an incident told an hour ago is told again inside the six hour gap")
	}
	if !again.Due(start.Add(6*time.Hour), 6*time.Hour) || !again.Due(start.Add(time.Hour), 0) {
		t.Fatal("an incident is not told again once the gap passed, or at every failure with no gap")
	}
	// Another error of the same job is an incident of its own
	other, fresh := b.Failed("job123456", "401 Unauthorized", "", start.Add(2*time.Hour), nil)
	if !fresh || other == first || other.Kind != "auth" || len(b.Of("job123456", true)) != 2 {
		t.Fatalf("another error: %+v", other)
	}
	if b.Of("", true)[0] != other {
		t.Fatal("incidents are not listed newest first")
	}
}

func TestIncidentsCloseOnARunThatWentWellOrAnAck(t *testing.T) {
	b := &Book{}
	i, _ := b.Failed("nightly", "timed out waiting for the model", "", start, nil)
	b.Told(i.ID, start)
	acked, _ := b.Failed("nightly", "quota exceeded", "", start, nil)
	if !b.Ack(acked.ID, start.Add(time.Minute)) || b.Ack(acked.ID, start.Add(2*time.Minute)) || acked.State != Closed || acked.Acked.IsZero() {
		t.Fatalf("ack: %+v", acked)
	}
	resolved := b.Recovered("nightly", start.Add(time.Hour))
	if len(resolved) != 1 || resolved[0] != i || i.State != Resolved || acked.State != Closed {
		t.Fatalf("a run that went well resolved %v; the acknowledged one is %s", resolved, acked.State)
	}
	if i.Due(start.Add(2*time.Hour), 0) || acked.Due(start.Add(2*time.Hour), 0) {
		t.Fatal("a closed or resolved incident is told")
	}
	// The same failure again opens the resolved incident again and tells it. The acknowledged one stays closed and silent
	reopened, fresh := b.Failed("nightly", "timed out waiting for the model", "", start.Add(3*time.Hour), nil)
	if !fresh || reopened != i || reopened.State != Detected || !reopened.Alerted.IsZero() || !reopened.Due(start.Add(3*time.Hour), time.Hour) {
		t.Fatalf("reopened %+v new %v", reopened, fresh)
	}
	silent, fresh := b.Failed("nightly", "quota exceeded", "", start.Add(3*time.Hour), nil)
	if fresh || silent.State != Closed || silent.Due(start.Add(30*time.Hour), time.Hour) || b.Told(silent.ID, start) {
		t.Fatalf("acknowledged incident after a new failure %+v", silent)
	}
}

func TestSignatureMasksLengthsOfTime(t *testing.T) {
	if Signature("j", "Run took 12 s and failed") != Signature("j", "run   took 340ms and FAILED") {
		t.Fatal("lengths of time or case or spaces changed the signature")
	}
	if Signature("j", "failed on step 1") == Signature("j", "failed on step 2") || Signature("j", "x") == Signature("k", "x") {
		t.Fatal("different failures or jobs share a signature")
	}
	long := strings.Repeat("a", 300)
	if Signature("j", long) != Signature("j", long+"b") {
		t.Fatal("a signature reads past 200 characters")
	}
}

func TestKindsOfFailure(t *testing.T) {
	cases := map[string]string{
		"HTTP 429 Too Many Requests": "rate_limit", "You hit the usage limit": "rate_limit", "Request timed out": "timeout",
		"401 from provider": "auth", "Delivery to slack failed": "delivery", "Invalid configuration": "config",
		"The script exited 2": "script", "Model overloaded": "agent", "": "unknown", "Something odd": "unknown", "error 4290": "unknown",
	}
	for text, want := range cases {
		if got := Classify(text); got != want {
			t.Errorf("%q: %s, want %s", text, got, want)
		}
	}
}

func TestErrorKeptMaskedAndBounded(t *testing.T) {
	b := &Book{}
	mask := func(text string) string { return strings.ReplaceAll(text, "sk-secret", "sk-...") }
	i, _ := b.Failed("j", "key sk-secret refused "+strings.Repeat("x", 600), "", start, mask)
	if strings.Contains(i.Error, "sk-secret") || len([]rune(i.Error)) != MaxError {
		t.Fatalf("error kept %d characters: %.40q", len([]rune(i.Error)), i.Error)
	}
	again := Read(b.Bytes())
	if got := again.Get(i.ID); got == nil || got.Error != i.Error || !got.First.Equal(start) {
		t.Fatalf("book read back %+v", got)
	}
	if len(Read([]byte("{broken")).Incidents) != 0 {
		t.Fatal("a file that does not read is no empty book")
	}
	b.Forget("j")
	if len(b.Incidents) != 0 {
		t.Fatal("the incidents of a job that went stayed")
	}
}

func TestBookKeepsItsSize(t *testing.T) {
	b := &Book{}
	for n := range kept + 20 {
		i, _ := b.Failed("j", "failure number "+strconv.Itoa(n), "", start.Add(time.Duration(n)*time.Minute), nil)
		b.Ack(i.ID, start)
	}
	open, _ := b.Failed("j", "still failing", "", start.Add(time.Hour*24), nil)
	if len(b.Incidents) != kept+1 || b.Get(open.ID) == nil {
		t.Fatalf("book holds %d incidents, want %d closed and the open one", len(b.Incidents), kept)
	}
}

func TestNudgeWords(t *testing.T) {
	if Nudge(2, 3) != "" || Nudge(5, 0) != "" {
		t.Fatal("a nudge below the threshold or with none")
	}
	if got := Nudge(3, 3); !strings.HasPrefix(got, "It failed 3 runs in a row") {
		t.Fatalf("nudge %q", got)
	}
}
