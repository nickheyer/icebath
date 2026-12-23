package authority

import (
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// ledgerInput returns a baseline valid Input for session sess-admit.
func ledgerInput() Input {
	return Input{Epoch: 1, Principal: "principal-a", Session: "sess-admit", Request: "req-1", Payload: map[string]any{"input": "hello"}}
}

// refusedOn reports whether err is an invalid_params refusal for field.
func refusedOn(err error, field string) bool {
	return errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, field, ""))
}

// TestAdmissionVocabulary pins valid intents, statuses, outcomes, and retirement candidate kinds.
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
		t.Errorf("OutcomeSteering = %q, want %q", OutcomeSteering, Steering)
	}
	if CandidateMedia != "media" || CandidateSpillover != "spillover" {
		t.Errorf("candidate kinds = %q, %q; want media, spillover", CandidateMedia, CandidateSpillover)
	}
	for _, status := range Statuses() {
		if want := status != AdmissionTerminal; status.Pending() != want {
			t.Errorf("%s.Pending() = %v, want %v", status, status.Pending(), want)
		}
	}
	if AdmissionStatus("finished").Pending() {
		t.Error("unknown status reported pending")
	}
	changed := Intents()
	changed[0] = IntentSteer
	if Intents()[0] != IntentQueue {
		t.Error("mutating Intents result affected subsequent calls")
	}
}

// TestAdmissionVocabularyChecks verifies Check, CheckSettle, and CapturedResult.Check validation.
func TestAdmissionVocabularyChecks(t *testing.T) {
	for _, intent := range Intents() {
		if err := intent.Check(); err != nil {
			t.Errorf("%s.Check() = %v, want nil", intent, err)
		}
	}
	for _, intent := range []AdmissionIntent{"", "later", "Queue", "queue "} {
		if err := intent.Check(); !refusedOn(err, "intent") {
			t.Errorf("AdmissionIntent(%q).Check() = %v, want invalid_params for intent", intent, err)
		}
	}
	for _, status := range Statuses() {
		if err := status.Check(); err != nil {
			t.Errorf("%s.Check() = %v, want nil", status, err)
		}
	}
	for _, status := range []AdmissionStatus{"", "finished", "QUEUED", "lost"} {
		if err := status.Check(); !refusedOn(err, "status") {
			t.Errorf("AdmissionStatus(%q).Check() = %v, want invalid_params for status", status, err)
		}
	}
	for _, outcome := range []AdmissionOutcome{OutcomeCompleted, OutcomeInterrupted, OutcomeRejected, OutcomeFailed} {
		if err := outcome.CheckSettle(); err != nil {
			t.Errorf("%s.CheckSettle() = %v, want nil", outcome, err)
		}
	}
	for _, outcome := range []AdmissionOutcome{"", OutcomeCancelled, OutcomeSteering, OutcomeSteered, "abandoned"} {
		if err := outcome.CheckSettle(); !refusedOn(err, "outcome") {
			t.Errorf("AdmissionOutcome(%q).CheckSettle() = %v, want invalid_params for outcome", outcome, err)
		}
	}
	for _, outcome := range []AdmissionOutcome{OutcomeCompleted, OutcomeInterrupted, OutcomeFailed} {
		if err := (CapturedResult{Outcome: outcome, Result: map[string]any{"text": "done"}}).Check(); err != nil {
			t.Errorf("CapturedResult(%s).Check() failed: %v", outcome, err)
		}
	}
	for _, outcome := range []AdmissionOutcome{"", OutcomeRejected, OutcomeCancelled, OutcomeSteering, OutcomeSteered} {
		if err := (CapturedResult{Outcome: outcome}).Check(); !refusedOn(err, "outcome") {
			t.Errorf("CapturedResult(%q).Check() = %v, want invalid_params for outcome", outcome, err)
		}
	}
}

// TestAdmissionRecord verifies Fence, ClaimedAdmission, SteerReplayed, and Input.Intended.
func TestAdmissionRecord(t *testing.T) {
	row := Admission{Seq: 1, ID: "adm-1", Request: "req-1", Principal: "principal-a", Session: "sess-admit", Payload: jsonx.NewObject(),
		Intent: IntentQueue, Status: AdmissionStarted, OwnerEpoch: 3, Generation: 7, Attempts: 1}
	if row.Fence() != (Fence{Epoch: 3, Generation: 7}) {
		t.Errorf("Fence = %+v, want {Epoch:3 Generation:7}", row.Fence())
	}
	claimed := ClaimedAdmission{Admission: row, TranscriptMark: 42, QueuedEpoch: 2}
	if claimed.Fence() != row.Fence() || claimed.ID != "adm-1" || claimed.Attempts != 1 || claimed.QueuedEpoch != 2 {
		t.Errorf("claimed row = %+v, want Fence=%+v ID=adm-1 Attempts=1 QueuedEpoch=2", claimed, row.Fence())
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
			t.Errorf("%s/%q SteerReplayed = %v, want %v", c.status, c.outcome, got, c.want)
		}
	}

	if got := (Input{}).Intended(); got != IntentQueue {
		t.Errorf("empty Input.Intended = %q, want queue", got)
	}
	if got := (Input{Intent: IntentRedirect}).Intended(); got != IntentRedirect {
		t.Errorf("redirect Input.Intended = %q, want redirect", got)
	}
}

// TestAdmissionGate verifies Gate evaluation, refusal copying, and dynamic re-evaluation.
func TestAdmissionGate(t *testing.T) {
	var none Gate
	if err := none.Raise(); err != nil {
		t.Errorf("nil Gate.Raise() = %v, want nil", err)
	}
	open := Gate(func() *GateRefusal { return nil })
	if err := open.Raise(); err != nil {
		t.Errorf("open Gate.Raise() = %v, want nil", err)
	}

	draining := GateRefusal{Reason: "runtime_draining", Field: "owner", Detail: "drain started"}
	err := draining.Gate().Raise()
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != "runtime_draining" || refusal.Field != "owner" || refusal.Detail != "drain started" {
		t.Fatalf("Gate.Raise() = %v, want runtime_draining on owner", err)
	}
	if !errors.Is(err, fault.ErrRefusal) || fault.StoreFailure(err) {
		t.Errorf("gate error should be ErrRefusal and not a store failure: %v", err)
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
		t.Errorf("first Raise() = %v after %d reads; want nil, 1", err, reads)
	}
	if err := drainAfter.Raise(); !errors.Is(err, draining.Refusal()) || reads != 2 {
		t.Errorf("second Raise() = %v after %d reads; want draining refusal, 2", err, reads)
	}

	decided := GateRefusal{Reason: fault.ReasonSessionBusy}
	gate := decided.Gate()
	decided.Reason = fault.ReasonQueueFull
	if err := gate.Raise(); !errors.Is(err, fault.Refuse(fault.ReasonSessionBusy, "", "")) {
		t.Errorf("Gate.Raise() = %v after source mutation, want session_busy", err)
	}
	if err := (GateRefusal{Reason: fault.ReasonPermissionDenied}).Gate().Raise(); !errors.Is(err, fault.ErrProofRejected) {
		t.Errorf("permission_denied Gate.Raise() = %v, want ErrProofRejected", err)
	}

	cut := GateRefusal{Reason: "runtime_draining", Field: strings.Repeat("f", 100), Detail: "drain\n\tstarted"}.Refusal()
	if len([]rune(cut.Field)) != 80 || cut.Detail != "drain started" {
		t.Errorf("truncated refusal field=%q detail=%q; want 80 runes and single-line detail", cut.Field, cut.Detail)
	}
}

// TestAdmissionQueueHead verifies QueueHead.Moved across zero and named heads.
func TestAdmissionQueueHead(t *testing.T) {
	cases := []struct {
		name    string
		head    QueueHead
		current string
		moved   bool
	}{
		{"zero head with queued row", QueueHead{}, "adm-1", false},
		{"zero head with empty queue", QueueHead{}, "", false},
		{"matching head", HeadAt("adm-1"), "adm-1", false},
		{"different row at front", HeadAt("adm-1"), "adm-2", true},
		{"queue became empty", HeadAt("adm-1"), "", true},
		{"empty head still empty", HeadAt(""), "", false},
		{"empty head gained row", HeadAt(""), "adm-1", true},
	}
	for _, c := range cases {
		if got := c.head.Moved(c.current); got != c.moved {
			t.Errorf("%s: Moved = %v, want %v", c.name, got, c.moved)
		}
	}
	if head := HeadAt("adm-1"); !head.Named || head.ID != "adm-1" {
		t.Errorf("HeadAt = %+v, want Named=true ID=adm-1", head)
	}
}

// TestAdmissionPrepareRefuses verifies validation ordering and invalid_params errors in Input.Prepare.
func TestAdmissionPrepareRefuses(t *testing.T) {
	cases := []struct {
		name   string
		change func(*Input)
		field  string
	}{
		{"empty principal", func(in *Input) { in.Principal = "" }, "principal_id"},
		{"principal exceeding 1024 runes", func(in *Input) { in.Principal = Principal(strings.Repeat("p", 1025)) }, "principal_id"},
		{"empty session", func(in *Input) { in.Session = "" }, "session_id"},
		{"session exceeding 1024 runes", func(in *Input) { in.Session = strings.Repeat("s", 1025) }, "session_id"},
		{"empty request", func(in *Input) { in.Request = "" }, "request_id"},
		{"non-UTF-8 request", func(in *Input) { in.Request = "r\xff" }, "request_id"},
		{"invalid intent", func(in *Input) { in.Intent = "later" }, "intent"},
		{"NaN payload", func(in *Input) { in.Payload = map[string]any{"bad": math.NaN()} }, "payload"},
		{"list payload", func(in *Input) { in.Payload = []any{"hello"} }, "payload"},
		{"string payload", func(in *Input) { in.Payload = "hello" }, "payload"},
		{"nil payload", func(in *Input) { in.Payload = nil }, "payload"},
		{"principal checked first", func(in *Input) { *in = Input{Intent: "later", Payload: math.NaN()} }, "principal_id"},
		{"session checked before request", func(in *Input) { in.Session, in.Request = "", "" }, "session_id"},
		{"request checked before intent", func(in *Input) { in.Request, in.Intent = "", "later" }, "request_id"},
		{"intent checked before payload", func(in *Input) { in.Intent, in.Payload = "later", nil }, "intent"},
	}
	for _, c := range cases {
		in := ledgerInput()
		c.change(&in)
		payload, digest, err := in.Prepare()
		if !refusedOn(err, c.field) || payload != "" || digest != "" {
			t.Errorf("%s: Prepare = %q, %q, %v; want invalid_params for %s", c.name, payload, digest, err, c.field)
		}
	}

	in := ledgerInput()
	in.Payload = map[string]any{"bad": math.Inf(1)}
	_, _, err := in.Prepare()
	if refusal, ok := fault.Refused(err); !ok || refusal.Field != "payload" || !strings.Contains(refusal.Detail, "NaN or infinity") {
		t.Errorf("Inf payload Prepare = %v, want payload detail mentioning NaN or infinity", err)
	}

	for _, epoch := range []Epoch{0, -1} {
		in := ledgerInput()
		in.Epoch = epoch
		if _, _, err := in.Prepare(); err != nil {
			t.Errorf("epoch %d: Prepare = %v, want nil (epoch checked at store fence)", epoch, err)
		}
	}
}

// TestAdmissionPrepareStores verifies stored payload serialization and canonical retry digest bytes.
func TestAdmissionPrepareStores(t *testing.T) {
	cases := []struct {
		name    string
		change  func(*Input)
		payload string
		digest  string
	}{
		{"contract input", func(*Input) {}, `{"input":"hello"}`,
			`{"payload":{"input":{"input":"hello"},"intent":"queue"},"target":"sess-admit"}`},
		{"steer", func(in *Input) { in.Intent = IntentSteer }, `{"input":"hello"}`,
			`{"payload":{"input":{"input":"hello"},"intent":"steer"},"target":"sess-admit"}`},
		{"redirect on different session", func(in *Input) { in.Intent, in.Session = IntentRedirect, "sess-other" }, `{"input":"hello"}`,
			`{"payload":{"input":{"input":"hello"},"intent":"redirect"},"target":"sess-other"}`},
		{"client stamp kept in stored payload only", func(in *Input) {
			in.Payload = map[string]any{"text": "same words", "surface_v1": map[string]any{"client": map[string]any{"name": "desktop"}}}
		}, `{"surface_v1":{"client":{"name":"desktop"}},"text":"same words"}`,
			`{"payload":{"input":{"text":"same words"},"intent":"queue"},"target":"sess-admit"}`},
		{"client stamp beside other surface keys", func(in *Input) {
			in.Payload = map[string]any{"text": "x", "surface_v1": map[string]any{"client": "c", "note": "n"}}
		}, `{"surface_v1":{"client":"c","note":"n"},"text":"x"}`,
			`{"payload":{"input":{"surface_v1":{"note":"n"},"text":"x"},"intent":"queue"},"target":"sess-admit"}`},
		{"ordered object sorted", func(in *Input) { in.Payload = jsonx.NewObject("b", int64(2), "a", "x") },
			`{"a":"x","b":2}`, `{"payload":{"input":{"a":"x","b":2},"intent":"queue"},"target":"sess-admit"}`},
		{"struct", func(in *Input) {
			in.Payload = struct {
				Text string `json:"text"`
				N    int    `json:"n"`
			}{Text: "x", N: 1}
		}, `{"n":1,"text":"x"}`, `{"payload":{"input":{"n":1,"text":"x"},"intent":"queue"},"target":"sess-admit"}`},
		{"float preserves decimal", func(in *Input) { in.Payload = map[string]any{"n": 1.0} }, `{"n":1.0}`,
			`{"payload":{"input":{"n":1.0},"intent":"queue"},"target":"sess-admit"}`},
		{"non-ASCII UTF-8", func(in *Input) { in.Payload = map[string]any{"t": "héllo 日本"} }, `{"t":"héllo 日本"}`,
			`{"payload":{"input":{"t":"héllo 日本"},"intent":"queue"},"target":"sess-admit"}`},
		{"split surrogate pair", func(in *Input) { in.Payload = map[string]any{"t": "\xed\xa0\xbd\xed\xb8\x80"} },
			`{"t":"` + escaped("d83d") + escaped("de00") + `"}`, `{"payload":{"input":{"t":"😀"},"intent":"queue"},"target":"sess-admit"}`},
		{"lone surrogate", func(in *Input) { in.Payload = map[string]any{"t": "\xed\xa0\xbd"} }, `{"t":"` + escaped("d83d") + `"}`,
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
			t.Errorf("%s: digest = %s, want %s (digest of %s)", c.name, digest, want, c.digest)
		}
		if again, err := AdmissionDigest(in.Session, payload, in.Intended()); err != nil || again != digest {
			t.Errorf("%s: AdmissionDigest = %s, %v; want %s", c.name, again, err, digest)
		}
	}
}

// TestAdmissionDigestIdentity verifies which input changes preserve or alter the exact-retry digest.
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
		{"client stamp", func(in *Input) {
			in.Payload = map[string]any{"text": "same words", "n": int64(1), "surface_v1": map[string]any{"client": "desktop-1"}}
		}},
		{"ordered object", func(in *Input) { in.Payload = jsonx.NewObject("n", int64(1), "text", "same words") }},
		{"json.Number int", func(in *Input) { in.Payload = map[string]any{"text": "same words", "n": json.Number("1")} }},
		{"uint8 int", func(in *Input) { in.Payload = map[string]any{"text": "same words", "n": uint8(1)} }},
		{"explicit queue intent", func(in *Input) { in.Intent = IntentQueue }},
		{"different epoch", func(in *Input) { in.Epoch = 9 }},
		{"different request id", func(in *Input) { in.Request = "req-2" }},
		{"different principal", func(in *Input) { in.Principal = PrincipalAPI.With("key-1") }},
		{"non-digest fields", func(in *Input) {
			in.Gate = GateRefusal{Reason: "runtime_draining"}.Gate()
			in.Replaces, in.Supersedes = "adm-0", "adm-1"
			in.Target = &APITarget{Settings: map[string]any{"model": "model-a"}, ClientKey: true}
			in.Rewrite = ActiveReplace{Session: "sess-admit", Active: []int64{1}}
			in.Fold = &QueuedFold{Admission: "adm-2", Skip: []string{"adm-3"}}
		}},
	}
	for _, c := range same {
		if got := digest(c.change); got != base {
			t.Errorf("%s: digest = %s, want %s", c.name, got, base)
		}
	}

	differ := []struct {
		name   string
		change func(*Input)
	}{
		{"different text", func(in *Input) { in.Payload = map[string]any{"text": "tampered", "n": int64(1)} }},
		{"steer", func(in *Input) { in.Intent = IntentSteer }},
		{"redirect", func(in *Input) { in.Intent = IntentRedirect }},
		{"different session", func(in *Input) { in.Session = "sess-other" }},
		{"float vs int", func(in *Input) { in.Payload = map[string]any{"text": "same words", "n": 1.0} }},
		{"explicit default value", func(in *Input) {
			in.Payload = map[string]any{"text": "same words", "n": int64(1), "m": int64(0)}
		}},
		{"surface key beside stamp", func(in *Input) {
			in.Payload = map[string]any{"text": "same words", "n": int64(1), "surface_v1": map[string]any{"client": "c", "note": "n"}}
		}},
	}
	for _, c := range differ {
		if got := digest(c.change); got == base {
			t.Errorf("%s: digest matched base %s, want distinct digest", c.name, base)
		}
	}
	if digest(func(in *Input) { in.Intent = IntentSteer }) == digest(func(in *Input) { in.Intent = IntentRedirect }) {
		t.Error("steer and redirect produced identical digests")
	}

	pair := digest(func(in *Input) { in.Payload = map[string]any{"t": "\xed\xa0\xbd\xed\xb8\x80"} })
	character := digest(func(in *Input) { in.Payload = map[string]any{"t": "😀"} })
	if pair != character {
		t.Errorf("split surrogate pair digest %s != character digest %s", pair, character)
	}
	sent, err := Fingerprint("sess-admit", map[string]any{"input": map[string]any{"t": "\xed\xa0\xbd\xed\xb8\x80"}, "intent": "queue"})
	if err != nil || sent == pair {
		t.Errorf("raw surrogate fingerprint = %s, %v; want distinct from stored digest %s", sent, err, pair)
	}
}

// TestAdmissionDigestRekeys verifies rehomed and retargeted AdmissionDigest recalculation.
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
		t.Errorf("rehomed digest = %s, want %s (not %s)", moved, want, digest)
	}

	retargeted := in
	retargeted.Payload = map[string]any{"text": "tick", "local_automation_v1": map[string]any{"owner": "sess-admit", "target": "sess-new"}}
	text, again, err := retargeted.Prepare()
	if err != nil {
		t.Fatalf("Prepare returned %v", err)
	}
	if text == payload || again == digest {
		t.Errorf("retargeted payload or digest unchanged: %s, %s", text, again)
	}
	if got, err := AdmissionDigest("sess-admit", text, IntentQueue); err != nil || got != again {
		t.Errorf("retargeted AdmissionDigest = %s, %v; want %s", got, err, again)
	}
}

// TestAdmissionDigestRefuses verifies invalid_params rejection for non-JSON payloads and NaN values.
func TestAdmissionDigestRefuses(t *testing.T) {
	for _, text := range []string{"", "not json", `{"a":`, `{"a":1} trailing`} {
		if got, err := AdmissionDigest("sess-admit", text, IntentQueue); !refusedOn(err, "payload") {
			t.Errorf("AdmissionDigest(%q) = %q, %v; want invalid_params for payload", text, got, err)
		}
	}
	if got, err := AdmissionDigest("sess-admit", `{"n":NaN}`, IntentQueue); !invalidParams(err) {
		t.Errorf("AdmissionDigest with NaN = %q, %v; want invalid_params", got, err)
	}
}

// TestRetryRewriteRefused verifies conflict unwrapping, refusal non-matching, and custom text on RetryRewriteRefused.
func TestRetryRewriteRefused(t *testing.T) {
	inner := &fault.RewindRefused{Session: "sess-retry", Reason: fault.RewindHistoryChanged}
	err := error(&RetryRewriteRefused{Session: "sess-retry", Err: inner})
	var conflict *fault.Conflict
	if !errors.As(err, &conflict) || conflict.Entity != "transcript" || conflict.ID != "sess-retry" || conflict.Error() != err.Error() {
		t.Errorf("unwrapped conflict = %+v, want transcript/sess-retry matching Error()", conflict)
	}
	if !errors.Is(err, fault.ErrConflict) || !errors.Is(err, fault.ErrRewindRefused) {
		t.Errorf("%v did not match ErrConflict and ErrRewindRefused", err)
	}
	var rewind *fault.RewindRefused
	if !errors.As(err, &rewind) || rewind != inner {
		t.Errorf("errors.As RewindRefused = %v, want %v", rewind, inner)
	}
	if _, refused := fault.Refused(err); refused || errors.Is(err, fault.ErrRefusal) {
		t.Errorf("%v should not match ErrRefusal", err)
	}
	if text := err.Error(); text == "" || !strings.HasSuffix(text, ".") {
		t.Errorf("default message = %q, want non-empty sentence", text)
	}

	plain := error(&RetryRewriteRefused{Session: "sess-retry", Text: "Transcript changed after retry was planned."})
	if plain.Error() != "Transcript changed after retry was planned." {
		t.Errorf("Error = %q, want custom text", plain.Error())
	}
	if errors.Is(plain, fault.ErrRewindRefused) || !errors.Is(plain, fault.ErrConflict) {
		t.Errorf("%v without Err should match ErrConflict only", plain)
	}
	var typed *RetryRewriteRefused
	if !errors.As(plain, &typed) || typed.Session != "sess-retry" {
		t.Errorf("errors.As RetryRewriteRefused = %v, want Session=sess-retry", typed)
	}
}

// TestTranscriptRewriteKinds verifies type switching over CarrierRewind and ActiveReplace.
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
		t.Errorf("kinds = %v, want %v", kinds, want)
	}
}
