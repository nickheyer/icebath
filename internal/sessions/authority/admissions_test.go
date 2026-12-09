package authority

import (
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// ledgerInput returns a valid input for the session sess-admit, the input the upstream admission contract cases start from.
func ledgerInput() Input {
	return Input{Epoch: 1, Principal: "principal-a", Session: "sess-admit", Request: "req-1", Payload: map[string]any{"input": "hello"}}
}

// refusedOn reports whether err is an invalid_params refusal for field.
func refusedOn(err error, field string) bool {
	return errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, field, ""))
}

// TestAdmissionVocabulary pins the stored values: the intents and the statuses the column checks allow, in their order, the outcomes the
// store writes, the pending statuses and the retirement candidate kinds.
func TestAdmissionVocabulary(t *testing.T) {
	if got := Intents(); !slices.Equal(got, []AdmissionIntent{"queue", "steer", "redirect"}) {
		t.Errorf("Intents = %v, want queue, steer, redirect", got)
	}
	if got := Statuses(); !slices.Equal(got, []AdmissionStatus{"queued", "started", "unknown", "terminal"}) {
		t.Errorf("Statuses = %v, want queued, started, unknown, terminal", got)
	}
	if got := PendingStatuses(); !slices.Equal(got, []AdmissionStatus{"queued", "started", "unknown"}) {
		t.Errorf("PendingStatuses = %v, want queued, started, unknown", got)
	}
	want := []AdmissionOutcome{"completed", "interrupted", "rejected", "failed", "cancelled", "steering", "steered"}
	if got := Outcomes(); !slices.Equal(got, want) {
		t.Errorf("Outcomes = %v, want %v", got, want)
	}
	if string(OutcomeSteering) != Steering {
		t.Errorf("OutcomeSteering = %q, want the shared Steering value %q", OutcomeSteering, Steering)
	}
	if CandidateMedia != "media" || CandidateSpillover != "spillover" {
		t.Errorf("the candidate kinds are %q and %q, want media and spillover", CandidateMedia, CandidateSpillover)
	}
	for _, status := range Statuses() {
		if want := status != AdmissionTerminal; status.Pending() != want {
			t.Errorf("%s.Pending() = %v, want %v", status, status.Pending(), want)
		}
	}
	if AdmissionStatus("finished").Pending() {
		t.Error("a status outside the vocabulary reads as pending")
	}
	changed := Intents()
	changed[0] = IntentSteer
	if Intents()[0] != IntentQueue {
		t.Error("a change to one Intents result reached the next call")
	}
}

// TestAdmissionVocabularyChecks checks that an intent or a status outside the stored vocabulary is an invalid_params refusal for its
// field, the way the upstream record refuses one where it is built, and that Settle and a captured result accept only their outcomes.
func TestAdmissionVocabularyChecks(t *testing.T) {
	for _, intent := range Intents() {
		if err := intent.Check(); err != nil {
			t.Errorf("%s.Check() = %v, want nil", intent, err)
		}
	}
	for _, intent := range []AdmissionIntent{"", "later", "Queue", "queue "} {
		if err := intent.Check(); !refusedOn(err, "intent") {
			t.Errorf("AdmissionIntent(%q).Check() = %v, want an invalid_params refusal for intent", intent, err)
		}
	}
	for _, status := range Statuses() {
		if err := status.Check(); err != nil {
			t.Errorf("%s.Check() = %v, want nil", status, err)
		}
	}
	for _, status := range []AdmissionStatus{"", "finished", "QUEUED", "lost"} {
		if err := status.Check(); !refusedOn(err, "status") {
			t.Errorf("AdmissionStatus(%q).Check() = %v, want an invalid_params refusal for status", status, err)
		}
	}
	for _, outcome := range []AdmissionOutcome{OutcomeCompleted, OutcomeInterrupted, OutcomeRejected, OutcomeFailed} {
		if err := outcome.CheckSettle(); err != nil {
			t.Errorf("%s.CheckSettle() = %v, want nil", outcome, err)
		}
	}
	for _, outcome := range []AdmissionOutcome{"", OutcomeCancelled, OutcomeSteering, OutcomeSteered, "abandoned"} {
		if err := outcome.CheckSettle(); !refusedOn(err, "outcome") {
			t.Errorf("AdmissionOutcome(%q).CheckSettle() = %v, want an invalid_params refusal for outcome", outcome, err)
		}
	}
	for _, outcome := range []AdmissionOutcome{OutcomeCompleted, OutcomeInterrupted, OutcomeFailed} {
		if err := (CapturedResult{Outcome: outcome, Result: map[string]any{"text": "done"}}).Check(); err != nil {
			t.Errorf("a captured %s result failed Check: %v", outcome, err)
		}
	}
	for _, outcome := range []AdmissionOutcome{"", OutcomeRejected, OutcomeCancelled, OutcomeSteering, OutcomeSteered} {
		if err := (CapturedResult{Outcome: outcome}).Check(); !refusedOn(err, "outcome") {
			t.Errorf("a captured %q result = %v, want an invalid_params refusal for outcome", outcome, err)
		}
	}
}

// TestAdmissionRecord checks the fence a row presents, that a claimed row carries the fields and the fence of its row, which rows
// SteerReplayed reports as a committed passed input, and that an input without an intent is a queue input.
func TestAdmissionRecord(t *testing.T) {
	row := Admission{Seq: 1, ID: "adm-1", Request: "req-1", Principal: "principal-a", Session: "sess-admit", Payload: jsonx.NewObject(),
		Intent: IntentQueue, Status: AdmissionStarted, OwnerEpoch: 3, Generation: 7, Attempts: 1}
	if row.Fence() != (Fence{Epoch: 3, Generation: 7}) {
		t.Errorf("Fence = %+v, want epoch 3 and generation 7", row.Fence())
	}
	claimed := ClaimedAdmission{Admission: row, TranscriptMark: 42, QueuedEpoch: 2}
	if claimed.Fence() != row.Fence() || claimed.ID != "adm-1" || claimed.Attempts != 1 || claimed.QueuedEpoch != 2 {
		t.Errorf("the claimed row reads %+v, want the row with its fence and queued epoch 2", claimed)
	}

	cases := []struct {
		status  AdmissionStatus
		outcome AdmissionOutcome
		want    bool
	}{
		{AdmissionTerminal, OutcomeSteering, true},
		{AdmissionTerminal, OutcomeSteered, true},
		{AdmissionTerminal, OutcomeCompleted, false},
		{AdmissionTerminal, OutcomeInterrupted, false},
		{AdmissionTerminal, OutcomeCancelled, false},
		{AdmissionQueued, "", false},
		{AdmissionStarted, "", false},
		{AdmissionUnknown, "", false},
	}
	for _, c := range cases {
		if got := (Admission{Status: c.status, Outcome: c.outcome}).SteerReplayed(); got != c.want {
			t.Errorf("a %s row with outcome %q: SteerReplayed = %v, want %v", c.status, c.outcome, got, c.want)
		}
	}

	if got := (Input{}).Intended(); got != IntentQueue {
		t.Errorf("Intended without an intent = %q, want queue", got)
	}
	if got := (Input{Intent: IntentRedirect}).Intended(); got != IntentRedirect {
		t.Errorf("Intended for a redirect = %q, want redirect", got)
	}
}

// TestAdmissionGate checks the gate a verb answers inside its write: nil and an open gate pass, a decided refusal comes back with its
// reason, field and detail as a refusal and never as a store failure, and a gate function is read again at every answer, so a drain
// that starts between two attempts of a write refuses the second.
func TestAdmissionGate(t *testing.T) {
	var none Gate
	if err := none.Raise(); err != nil {
		t.Errorf("a nil gate answered %v, want nil", err)
	}
	open := Gate(func() *GateRefusal { return nil })
	if err := open.Raise(); err != nil {
		t.Errorf("an open gate answered %v, want nil", err)
	}

	draining := GateRefusal{Reason: "runtime_draining", Field: "owner", Detail: "drain started"}
	err := draining.Gate().Raise()
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != "runtime_draining" || refusal.Field != "owner" || refusal.Detail != "drain started" {
		t.Fatalf("a decided gate answered %v, want the runtime_draining refusal on owner with its detail", err)
	}
	if !errors.Is(err, fault.ErrRefusal) || fault.StoreFailure(err) {
		t.Errorf("a gate refusal is not a refusal, or reads as a store failure: %v", err)
	}

	reads := 0
	drainAfter := Gate(func() *GateRefusal {
		reads++
		if reads <= 1 {
			return nil
		}
		return &draining
	})
	if err := drainAfter.Raise(); err != nil || reads != 1 {
		t.Errorf("the first answer = %v after %d reads, want nil after one", err, reads)
	}
	if err := drainAfter.Raise(); !errors.Is(err, draining.Refusal()) || reads != 2 {
		t.Errorf("the second answer = %v after %d reads, want the drain refusal after two", err, reads)
	}

	decided := GateRefusal{Reason: fault.ReasonSessionBusy}
	gate := decided.Gate()
	decided.Reason = fault.ReasonQueueFull
	if err := gate.Raise(); !errors.Is(err, fault.Refuse(fault.ReasonSessionBusy, "", "")) {
		t.Errorf("a decided gate answered %v after its refusal changed, want the session_busy it was made with", err)
	}
	if err := (GateRefusal{Reason: fault.ReasonPermissionDenied}).Gate().Raise(); !errors.Is(err, fault.ErrProofRejected) {
		t.Errorf("a permission_denied gate answered %v, want a refusal of kind ErrProofRejected", err)
	}

	cut := GateRefusal{Reason: "runtime_draining", Field: strings.Repeat("f", 100), Detail: "drain\n\tstarted"}.Refusal()
	if len([]rune(cut.Field)) != 80 || cut.Detail != "drain started" {
		t.Errorf("the gate refusal kept field %q and detail %q, want 80 characters and one line", cut.Field, cut.Detail)
	}
}

// TestAdmissionQueueHead checks the head rule of a claim: the zero head takes whatever is at the front, and a named head moves when
// another row, or no row, is at the front now.
func TestAdmissionQueueHead(t *testing.T) {
	cases := []struct {
		name    string
		head    QueueHead
		current string
		moved   bool
	}{
		{"any head with a row queued", QueueHead{}, "adm-1", false},
		{"any head with no row queued", QueueHead{}, "", false},
		{"the row the caller saw", HeadAt("adm-1"), "adm-1", false},
		{"another row at the front", HeadAt("adm-1"), "adm-2", true},
		{"the queue emptied", HeadAt("adm-1"), "", true},
		{"no row seen and none queued", HeadAt(""), "", false},
		{"no row seen and one queued since", HeadAt(""), "adm-1", true},
	}
	for _, c := range cases {
		if got := c.head.Moved(c.current); got != c.moved {
			t.Errorf("%s: Moved = %v, want %v", c.name, got, c.moved)
		}
	}
	if head := HeadAt("adm-1"); !head.Named || head.ID != "adm-1" {
		t.Errorf("HeadAt = %+v, want a named head for adm-1", head)
	}
}

// TestAdmissionPrepareRefuses checks the checks before the store in upstream order: the principal, the session and the request id as
// identity texts, the intent, then the payload encoding, each an invalid_params refusal for its field that returns no text, while the
// epoch is left to the store fence.
func TestAdmissionPrepareRefuses(t *testing.T) {
	cases := []struct {
		name   string
		change func(*Input)
		field  string
	}{
		{"empty principal", func(in *Input) { in.Principal = "" }, "principal_id"},
		{"principal past 1024 characters", func(in *Input) { in.Principal = Principal(strings.Repeat("p", 1025)) }, "principal_id"},
		{"empty session", func(in *Input) { in.Session = "" }, "session_id"},
		{"session past 1024 characters", func(in *Input) { in.Session = strings.Repeat("s", 1025) }, "session_id"},
		{"empty request", func(in *Input) { in.Request = "" }, "request_id"},
		{"request that is not UTF-8", func(in *Input) { in.Request = "r\xff" }, "request_id"},
		{"intent outside the vocabulary", func(in *Input) { in.Intent = "later" }, "intent"},
		{"NaN in the payload", func(in *Input) { in.Payload = map[string]any{"bad": math.NaN()} }, "payload"},
		{"payload that is a list", func(in *Input) { in.Payload = []any{"hello"} }, "payload"},
		{"payload that is text", func(in *Input) { in.Payload = "hello" }, "payload"},
		{"no payload", func(in *Input) { in.Payload = nil }, "payload"},
		{"the principal before every other check", func(in *Input) { *in = Input{Intent: "later", Payload: math.NaN()} }, "principal_id"},
		{"the session before the request", func(in *Input) { in.Session, in.Request = "", "" }, "session_id"},
		{"the request before the intent", func(in *Input) { in.Request, in.Intent = "", "later" }, "request_id"},
		{"the intent before the payload", func(in *Input) { in.Intent, in.Payload = "later", nil }, "intent"},
	}
	for _, c := range cases {
		in := ledgerInput()
		c.change(&in)
		payload, digest, err := in.Prepare()
		if !refusedOn(err, c.field) || payload != "" || digest != "" {
			t.Errorf("%s: Prepare = %q, %q, %v, want an invalid_params refusal for %s", c.name, payload, digest, err, c.field)
		}
	}

	in := ledgerInput()
	in.Payload = map[string]any{"bad": math.Inf(1)}
	_, _, err := in.Prepare()
	if refusal, ok := fault.Refused(err); !ok || refusal.Field != "payload" || !strings.Contains(refusal.Detail, "NaN or an infinity") {
		t.Errorf("an infinite payload number: Prepare = %v, want the encoding detail on the payload field", err)
	}

	for _, epoch := range []Epoch{0, -1} {
		in := ledgerInput()
		in.Epoch = epoch
		if _, _, err := in.Prepare(); err != nil {
			t.Errorf("epoch %d: Prepare = %v, want nil, because the store fence answers an epoch", epoch, err)
		}
	}
}

// TestAdmissionPrepareStores checks the stored payload text and the digest byte for byte: the digest is the SHA-256 of the canonical
// object holding the input without its client stamp, the intent and the session, read back from the stored text, so a split surrogate
// pair digests as its character and a lone surrogate keeps its three bytes.
func TestAdmissionPrepareStores(t *testing.T) {
	cases := []struct {
		name    string
		change  func(*Input)
		payload string
		digest  string
	}{
		{"the upstream contract input", func(*Input) {}, `{"input":"hello"}`,
			`{"payload":{"input":{"input":"hello"},"intent":"queue"},"target":"sess-admit"}`},
		{"a steer", func(in *Input) { in.Intent = IntentSteer }, `{"input":"hello"}`,
			`{"payload":{"input":{"input":"hello"},"intent":"steer"},"target":"sess-admit"}`},
		{"a redirect on another session", func(in *Input) { in.Intent, in.Session = IntentRedirect, "sess-other" }, `{"input":"hello"}`,
			`{"payload":{"input":{"input":"hello"},"intent":"redirect"},"target":"sess-other"}`},
		{"the stamp stays stored and leaves the digest", func(in *Input) {
			in.Payload = map[string]any{"text": "same words", "surface_v1": map[string]any{"client": map[string]any{"name": "desktop"}}}
		}, `{"surface_v1":{"client":{"name":"desktop"}},"text":"same words"}`,
			`{"payload":{"input":{"text":"same words"},"intent":"queue"},"target":"sess-admit"}`},
		{"the stamp beside another surface key", func(in *Input) {
			in.Payload = map[string]any{"text": "x", "surface_v1": map[string]any{"client": "c", "note": "n"}}
		}, `{"surface_v1":{"client":"c","note":"n"},"text":"x"}`,
			`{"payload":{"input":{"surface_v1":{"note":"n"},"text":"x"},"intent":"queue"},"target":"sess-admit"}`},
		{"an ordered object comes out sorted", func(in *Input) { in.Payload = jsonx.NewObject("b", int64(2), "a", "x") },
			`{"a":"x","b":2}`, `{"payload":{"input":{"a":"x","b":2},"intent":"queue"},"target":"sess-admit"}`},
		{"a struct", func(in *Input) {
			in.Payload = struct {
				Text string `json:"text"`
				N    int    `json:"n"`
			}{Text: "x", N: 1}
		}, `{"n":1,"text":"x"}`, `{"payload":{"input":{"n":1,"text":"x"},"intent":"queue"},"target":"sess-admit"}`},
		{"a float keeps its point", func(in *Input) { in.Payload = map[string]any{"n": 1.0} }, `{"n":1.0}`,
			`{"payload":{"input":{"n":1.0},"intent":"queue"},"target":"sess-admit"}`},
		{"text past ASCII stays UTF-8", func(in *Input) { in.Payload = map[string]any{"t": "héllo 日本"} }, `{"t":"héllo 日本"}`,
			`{"payload":{"input":{"t":"héllo 日本"},"intent":"queue"},"target":"sess-admit"}`},
		{"a split surrogate pair", func(in *Input) { in.Payload = map[string]any{"t": "\xed\xa0\xbd\xed\xb8\x80"} },
			`{"t":"` + escaped("d83d") + escaped("de00") + `"}`, `{"payload":{"input":{"t":"😀"},"intent":"queue"},"target":"sess-admit"}`},
		{"a lone surrogate", func(in *Input) { in.Payload = map[string]any{"t": "\xed\xa0\xbd"} }, `{"t":"` + escaped("d83d") + `"}`,
			`{"payload":{"input":{"t":"` + "\xed\xa0\xbd" + `"},"intent":"queue"},"target":"sess-admit"}`},
	}
	for _, c := range cases {
		in := ledgerInput()
		c.change(&in)
		payload, digest, err := in.Prepare()
		if err != nil {
			t.Errorf("%s: Prepare returned %v", c.name, err)
			continue
		}
		if payload != c.payload {
			t.Errorf("%s: stored payload = %s, want %s", c.name, payload, c.payload)
		}
		if want := sha256Hex(c.digest); digest != want {
			t.Errorf("%s: digest = %s, want %s, the digest of %s", c.name, digest, want, c.digest)
		}
		if again, err := AdmissionDigest(in.Session, payload, in.Intended()); err != nil || again != digest {
			t.Errorf("%s: AdmissionDigest over the stored text = %s, %v, want %s", c.name, again, err, digest)
		}
	}
}

// TestAdmissionDigestIdentity checks which inputs are one exact retry. The client stamp, the key order, the Go type of an int, a split
// surrogate pair against its character, the epoch and the extras leave the digest alone, and so do the principal and the request id,
// which key the row instead. The input, the intent, the session, a float against an int and a key with its default value each move it.
func TestAdmissionDigestIdentity(t *testing.T) {
	digest := func(change func(*Input)) string {
		t.Helper()
		in := ledgerInput()
		in.Payload = map[string]any{"text": "same words", "n": int64(1)}
		change(&in)
		_, got, err := in.Prepare()
		if err != nil {
			t.Fatalf("Prepare returned %v", err)
		}
		return got
	}
	base := digest(func(*Input) {})

	same := []struct {
		name   string
		change func(*Input)
	}{
		{"a client stamp", func(in *Input) {
			in.Payload = map[string]any{"text": "same words", "n": int64(1), "surface_v1": map[string]any{"client": "desktop-1"}}
		}},
		{"an ordered object", func(in *Input) { in.Payload = jsonx.NewObject("n", int64(1), "text", "same words") }},
		{"an int as number text", func(in *Input) { in.Payload = map[string]any{"text": "same words", "n": json.Number("1")} }},
		{"an int of another Go type", func(in *Input) { in.Payload = map[string]any{"text": "same words", "n": uint8(1)} }},
		{"the queue intent spelled out", func(in *Input) { in.Intent = IntentQueue }},
		{"another epoch", func(in *Input) { in.Epoch = 9 }},
		{"another request id", func(in *Input) { in.Request = "req-2" }},
		{"another principal", func(in *Input) { in.Principal = PrincipalAPI.With("key-1") }},
		{"the extras", func(in *Input) {
			in.Gate = GateRefusal{Reason: "runtime_draining"}.Gate()
			in.Replaces, in.Supersedes = "adm-0", "adm-1"
			in.Target = &APITarget{Settings: map[string]any{"model": "model-a"}, ClientKey: true}
			in.Rewrite = ActiveReplace{Session: "sess-admit", Active: []int64{1}}
			in.Fold = &QueuedFold{Admission: "adm-2", Skip: []string{"adm-3"}}
		}},
	}
	for _, c := range same {
		if got := digest(c.change); got != base {
			t.Errorf("%s: digest = %s, want the base digest %s", c.name, got, base)
		}
	}

	differ := []struct {
		name   string
		change func(*Input)
	}{
		{"another text", func(in *Input) { in.Payload = map[string]any{"text": "tampered", "n": int64(1)} }},
		{"a steer", func(in *Input) { in.Intent = IntentSteer }},
		{"a redirect", func(in *Input) { in.Intent = IntentRedirect }},
		{"another session", func(in *Input) { in.Session = "sess-other" }},
		{"a float in place of an int", func(in *Input) { in.Payload = map[string]any{"text": "same words", "n": 1.0} }},
		{"a key with its default value", func(in *Input) {
			in.Payload = map[string]any{"text": "same words", "n": int64(1), "m": int64(0)}
		}},
		{"a surface key beside the stamp", func(in *Input) {
			in.Payload = map[string]any{"text": "same words", "n": int64(1), "surface_v1": map[string]any{"client": "c", "note": "n"}}
		}},
	}
	for _, c := range differ {
		if got := digest(c.change); got == base {
			t.Errorf("%s: digest equals the base digest %s, want another", c.name, base)
		}
	}
	if digest(func(in *Input) { in.Intent = IntentSteer }) == digest(func(in *Input) { in.Intent = IntentRedirect }) {
		t.Error("a steer and a redirect of one input share a digest, want two")
	}

	pair := digest(func(in *Input) { in.Payload = map[string]any{"t": "\xed\xa0\xbd\xed\xb8\x80"} })
	character := digest(func(in *Input) { in.Payload = map[string]any{"t": "😀"} })
	if pair != character {
		t.Errorf("a split surrogate pair digests as %s and its character as %s, want one digest", pair, character)
	}
	sent, err := Fingerprint("sess-admit", map[string]any{"input": map[string]any{"t": "\xed\xa0\xbd\xed\xb8\x80"}, "intent": "queue"})
	if err != nil || sent == pair {
		t.Errorf("a fingerprint over the pair as sent = %s, %v, want a digest other than the stored one %s", sent, err, pair)
	}
}

// TestAdmissionDigestRekeys checks the two digests a store writes again for a queued row: a rehome keys the stored text to the new
// session, and a retarget keys the changed payload to the session that still owns the queue.
func TestAdmissionDigestRekeys(t *testing.T) {
	in := ledgerInput()
	in.Payload = map[string]any{"text": "tick", "local_automation_v1": map[string]any{"owner": "sess-admit", "target": "sess-old"}}
	payload, digest, err := in.Prepare()
	if err != nil {
		t.Fatalf("Prepare returned %v", err)
	}

	moved, err := AdmissionDigest("sess-new", payload, in.Intended())
	if err != nil {
		t.Fatalf("AdmissionDigest returned %v", err)
	}
	rehomed := in
	rehomed.Session = "sess-new"
	if _, want, err := rehomed.Prepare(); err != nil || moved == digest || moved != want {
		t.Errorf("the rehomed digest = %s, want %s from an admission on the new session, not the old %s", moved, want, digest)
	}

	retargeted := in
	retargeted.Payload = map[string]any{"text": "tick", "local_automation_v1": map[string]any{"owner": "sess-admit", "target": "sess-new"}}
	text, again, err := retargeted.Prepare()
	if err != nil {
		t.Fatalf("Prepare returned %v", err)
	}
	if text == payload || again == digest {
		t.Errorf("a retargeted payload kept the stored text or the digest: %s, %s", text, again)
	}
	if got, err := AdmissionDigest("sess-admit", text, IntentQueue); err != nil || got != again {
		t.Errorf("AdmissionDigest over the retargeted text = %s, %v, want %s", got, err, again)
	}
}

// TestAdmissionDigestRefuses checks that stored text that is not JSON is an invalid_params refusal for payload, and that a NaN read
// back from stored text is refused by the fingerprint.
func TestAdmissionDigestRefuses(t *testing.T) {
	for _, text := range []string{"", "not json", `{"a":`, `{"a":1} trailing`} {
		if got, err := AdmissionDigest("sess-admit", text, IntentQueue); !refusedOn(err, "payload") {
			t.Errorf("AdmissionDigest(%q) = %q, %v, want an invalid_params refusal for payload", text, got, err)
		}
	}
	if got, err := AdmissionDigest("sess-admit", `{"n":NaN}`, IntentQueue); !invalidParams(err) {
		t.Errorf("AdmissionDigest over a NaN = %q, %v, want an invalid_params refusal", got, err)
	}
}

// TestRetryRewriteRefused checks that a refused /retry rewrite is a conflict on the transcript and never a refusal, with the usual
// sentence or the given text, and that the failure of the rewrite stays in its chain.
func TestRetryRewriteRefused(t *testing.T) {
	inner := &fault.RewindRefused{Session: "sess-retry", Reason: fault.RewindHistoryChanged}
	err := error(&RetryRewriteRefused{Session: "sess-retry", Err: inner})
	var conflict *fault.Conflict
	if !errors.As(err, &conflict) || conflict.Entity != "transcript" || conflict.ID != "sess-retry" || conflict.Error() != err.Error() {
		t.Errorf("the conflict in the chain = %+v, want the transcript of sess-retry with the same sentence", conflict)
	}
	if !errors.Is(err, fault.ErrConflict) || !errors.Is(err, fault.ErrRewindRefused) {
		t.Errorf("%v does not match ErrConflict and the rewind refusal behind it", err)
	}
	var rewind *fault.RewindRefused
	if !errors.As(err, &rewind) || rewind != inner {
		t.Errorf("errors.As found %v, want the rewind refusal that failed the rewrite", rewind)
	}
	if _, refused := fault.Refused(err); refused || errors.Is(err, fault.ErrRefusal) {
		t.Errorf("%v reads as a refusal, want a conflict", err)
	}
	if text := err.Error(); text == "" || !strings.HasSuffix(text, ".") {
		t.Errorf("the usual sentence is %q, want a full sentence", text)
	}

	plain := error(&RetryRewriteRefused{Session: "sess-retry", Text: "The transcript moved since the retry was planned."})
	if plain.Error() != "The transcript moved since the retry was planned." {
		t.Errorf("Error = %q, want the given text", plain.Error())
	}
	if errors.Is(plain, fault.ErrRewindRefused) || !errors.Is(plain, fault.ErrConflict) {
		t.Errorf("%v without a failure must match ErrConflict and nothing behind it", plain)
	}
	var typed *RetryRewriteRefused
	if !errors.As(plain, &typed) || typed.Session != "sess-retry" {
		t.Errorf("errors.As found %v, want the refused rewrite of sess-retry", typed)
	}
}

// TestTranscriptRewriteKinds checks that both /retry rewrites are transcript rewrites a store tells apart by their type.
func TestTranscriptRewriteKinds(t *testing.T) {
	rewrites := []TranscriptRewrite{
		CarrierRewind{Session: "sess-retry", Row: 4, Active: []int64{3, 4}, Content: "ask"},
		ActiveReplace{Session: "sess-retry", Messages: []*sessionsv1.Message{{Text: "first"}}, Active: []int64{1, 2}},
	}
	var kinds []string
	for _, rewrite := range rewrites {
		switch r := rewrite.(type) {
		case CarrierRewind:
			kinds = append(kinds, "rewind to "+r.Content)
		case ActiveReplace:
			kinds = append(kinds, "replace with "+r.Messages[0].GetText())
		}
	}
	if want := []string{"rewind to ask", "replace with first"}; !slices.Equal(kinds, want) {
		t.Errorf("the rewrites read as %v, want %v", kinds, want)
	}
}
