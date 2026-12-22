package incidents

import (
	"regexp"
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
		t.Fatal("new incident should be due for alert")
	}
	b.Told(first.ID, start)
	// Same failure with a different duration maps to the same incident and respects the repeat alert gap.
	again, fresh := b.Failed("job123456", "Provider returned 500 after 9 seconds", "out/2.md", start.Add(time.Hour), nil)
	if fresh || again != first || again.Failures != 2 || again.Since != 1 || again.Output != "out/2.md" {
		t.Fatalf("second failure %+v new=%v", again, fresh)
	}
	if again.Due(start.Add(time.Hour), 6*time.Hour) {
		t.Fatal("incident alerted 1h ago should not alert inside 6h gap")
	}
	if !again.Due(start.Add(6*time.Hour), 6*time.Hour) || !again.Due(start.Add(time.Hour), 0) {
		t.Fatal("incident should be due once gap elapses or when gap is 0")
	}
	// Distinct error for the same job opens a separate incident.
	other, fresh := b.Failed("job123456", "401 Unauthorized", "", start.Add(2*time.Hour), nil)
	if !fresh || other == first || other.Kind != "auth" || len(b.Of("job123456", true)) != 2 {
		t.Fatalf("distinct error = %+v", other)
	}
	if b.Of("", true)[0] != other {
		t.Fatal("incidents should be ordered newest first")
	}
}

func TestIncidentsCloseOnARunThatWentWellOrAnAck(t *testing.T) {
	b := &Book{}
	i, _ := b.Failed("nightly", "timed out waiting for the model", "", start, nil)
	b.Told(i.ID, start)
	acked, _ := b.Failed("nightly", "quota exceeded", "", start, nil)
	if !b.Ack(acked.ID, start.Add(time.Minute)) || b.Ack(acked.ID, start.Add(2*time.Minute)) || acked.State != Closed || acked.Acked.IsZero() {
		t.Fatalf("ack = %+v", acked)
	}
	resolved := b.Recovered("nightly", start.Add(time.Hour))
	if len(resolved) != 1 || resolved[0] != i || i.State != Resolved || acked.State != Closed {
		t.Fatalf("Recovered returned %v, acked state = %s", resolved, acked.State)
	}
	if i.Due(start.Add(2*time.Hour), 0) || acked.Due(start.Add(2*time.Hour), 0) {
		t.Fatal("closed or resolved incident should not be due")
	}
	// Recurring failures reopen resolved incidents, while acknowledged incidents stay closed.
	reopened, fresh := b.Failed("nightly", "timed out waiting for the model", "", start.Add(3*time.Hour), nil)
	if !fresh || reopened != i || reopened.State != Detected || !reopened.Alerted.IsZero() || !reopened.Due(start.Add(3*time.Hour), time.Hour) {
		t.Fatalf("reopened %+v new=%v", reopened, fresh)
	}
	silent, fresh := b.Failed("nightly", "quota exceeded", "", start.Add(3*time.Hour), nil)
	if fresh || silent.State != Closed || silent.Due(start.Add(30*time.Hour), time.Hour) || b.Told(silent.ID, start) {
		t.Fatalf("acknowledged incident after new failure = %+v", silent)
	}
}

// TestAckClosesOnlyOpenIncidents verifies that an acknowledgement closes a detected or alerted incident, and is refused for a resolved
// or an already closed one, which keep their state and times.
func TestAckClosesOnlyOpenIncidents(t *testing.T) {
	b := &Book{}
	detected, _ := b.Failed("nightly", "timed out waiting for the model", "", start, nil)
	alerted, _ := b.Failed("nightly", "quota exceeded", "", start, nil)
	b.Told(alerted.ID, start)
	resolved, _ := b.Failed("hourly", "401 Unauthorized", "", start, nil)
	b.Recovered("hourly", start.Add(time.Minute))
	closed, _ := b.Failed("weekly", "script exited 2", "", start, nil)
	b.Ack(closed.ID, start.Add(time.Minute))
	acked := start.Add(time.Hour)
	for _, i := range []*Incident{detected, alerted} {
		if !b.Ack(i.ID, acked) || i.State != Closed || !i.Acked.Equal(acked) || !i.Closed.Equal(acked) {
			t.Errorf("acknowledging open incident %s = %+v, want it closed at %v", i.ID, i, acked)
		}
	}
	for _, c := range []struct {
		incident      *Incident
		state         string
		acked, closed time.Time
	}{
		{resolved, Resolved, time.Time{}, start.Add(time.Minute)},
		{closed, Closed, start.Add(time.Minute), start.Add(time.Minute)},
	} {
		if b.Ack(c.incident.ID, acked) {
			t.Errorf("acknowledging %s incident %s succeeded, want it refused", c.state, c.incident.ID)
		}
		if c.incident.State != c.state || !c.incident.Acked.Equal(c.acked) || !c.incident.Closed.Equal(c.closed) {
			t.Errorf("refused acknowledgement changed incident %s to %+v, want state %s, acked %v, closed %v", c.incident.ID, c.incident,
				c.state, c.acked, c.closed)
		}
	}
	if b.Ack("missing_000000000000", acked) {
		t.Error("acknowledging a missing incident succeeded")
	}
}

func TestSignatureMasksLengthsOfTime(t *testing.T) {
	if Signature("j", "Run took 12 s and failed") != Signature("j", "run   took 340ms and FAILED") {
		t.Fatal("durations, case, or whitespace affected signature")
	}
	if Signature("j", "failed on step 1") == Signature("j", "failed on step 2") || Signature("j", "x") == Signature("k", "x") {
		t.Fatal("distinct failures or jobs produced identical signatures")
	}
	long := strings.Repeat("a", 300)
	if Signature("j", long) != Signature("j", long+"b") {
		t.Fatal("signature did not truncate input at 200 characters")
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

// TestKindsAgreeWithWordPatterns verifies that Classify picks the same kind as the rules written as regexps, a status code bounded by \b
// or a quoted phrase, over codes touching letters, digits, underscores, punctuation, and bytes outside ASCII.
func TestKindsAgreeWithWordPatterns(t *testing.T) {
	rules := []struct {
		kind     string
		patterns []string
	}{
		{"rate_limit", []string{`\b429\b`, "rate limit", "usage limit", "quota"}},
		{"timeout", []string{"timeout", "timed out"}},
		{"auth", []string{`\b401\b`, "unauthorized", "authentication", "auth"}},
		{"delivery", []string{"delivery", "deliver", "delivering"}},
		{"config", []string{"config", "configuration", "validation"}},
		{"script", []string{"script", "no_agent"}},
		{"agent", []string{"agent", "model", "provider", "inference"}},
	}
	classify := func(text string) string {
		if text = normal(text); text == "" {
			return "unknown"
		}
		for _, rule := range rules {
			for _, pattern := range rule.patterns {
				if !strings.HasPrefix(pattern, `\b`) {
					pattern = regexp.QuoteMeta(pattern)
				}
				if regexp.MustCompile(pattern).MatchString(text) {
					return rule.kind
				}
			}
		}
		return "unknown"
	}
	texts := []string{"", " ", "429", "401", "x429", "429x", "4290", "1429", "_429", "429_", "-429-", "(429)", "429.", "a 429 b",
		"1429 then 429", "4290 4291", "é429", "429é", "\xff429", "429\xff", "status 401: unauthorized", "4011", "a401", "401_x",
		"Rate Limit", "rate  limit", "rate\tlimit", "QUOTA", "timed\u00a0out", "no_agent", "No_Agent", "deliverable", "configure",
		"inference provider", "authority", "scripted model", "nothing to see", "4 29", "42 9", "\u2028429\u2028"}
	for _, text := range texts {
		if got, want := Classify(text), classify(text); got != want {
			t.Errorf("Classify(%q) = %s, want %s", text, got, want)
		}
	}
}

func TestErrorKeptMaskedAndBounded(t *testing.T) {
	b := &Book{}
	mask := func(text string) string { return strings.ReplaceAll(text, "sk-secret", "sk-...") }
	i, _ := b.Failed("j", "key sk-secret refused "+strings.Repeat("x", 600), "", start, mask)
	if strings.Contains(i.Error, "sk-secret") || len([]rune(i.Error)) != MaxError {
		t.Fatalf("stored error length = %d: %.40q", len([]rune(i.Error)), i.Error)
	}
	again := Read(b.Bytes())
	if got := again.Get(i.ID); got == nil || got.Error != i.Error || !got.First.Equal(start) {
		t.Fatalf("round-trip incident = %+v", got)
	}
	if len(Read([]byte("{broken")).Incidents) != 0 {
		t.Fatal("invalid JSON should produce an empty book")
	}
	b.Forget("j")
	if len(b.Incidents) != 0 {
		t.Fatal("Forget did not remove job incidents")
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
		t.Fatalf("book has %d incidents, want %d closed plus 1 open", len(b.Incidents), kept)
	}
}

func TestNudgeWords(t *testing.T) {
	if Nudge(2, 3) != "" || Nudge(5, 0) != "" {
		t.Fatal("Nudge should return empty below threshold or when disabled")
	}
	if got := Nudge(3, 3); !strings.HasPrefix(got, "Failed 3 runs in a row") {
		t.Fatalf("Nudge = %q", got)
	}
}
