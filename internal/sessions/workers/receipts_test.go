package workers_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
)

// TestIdentCheckRefusesSequencesBelowOne checks the pre-store check of the receipt coordinates: a sequence below 1 is invalid_params
// for sequence, any sequence from 1 passes whatever the ids hold, and Fence carries the epoch and the generation.
func TestIdentCheckRefusesSequencesBelowOne(t *testing.T) {
	for _, sequence := range []int64{0, -1, math.MinInt64} {
		err := workers.Ident{Epoch: 1, Execution: "e", Session: "s", Sequence: sequence}.Check()
		if !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "sequence", "")) {
			t.Errorf("sequence %d: Check = %v, want invalid_params for sequence", sequence, err)
		}
	}
	for _, at := range []workers.Ident{{Sequence: 1}, {Epoch: 3, Execution: "e", Session: "s", Generation: 2, Sequence: 9}} {
		if err := at.Check(); err != nil {
			t.Errorf("%+v: Check = %v, want nil", at, err)
		}
	}
	at := workers.Ident{Epoch: 3, Generation: 2, Sequence: 1}
	if fence := at.Fence(); fence != (authority.Fence{Epoch: 3, Generation: 2}) {
		t.Errorf("Fence = %+v, want epoch 3 at generation 2", fence)
	}
}

// TestEncodeGivesTheCanonicalObject checks the payload text of a receipt: sorted compact JSON from a map or from raw text, invalid_params
// for anything that is not an object or holds NaN, and the size bound counted in UTF-8 bytes up to MaxPayload exactly.
func TestEncodeGivesTheCanonicalObject(t *testing.T) {
	cases := []struct {
		name    string
		payload any
		want    string
	}{
		{"map", map[string]any{"b": int64(1), "a": []any{true, nil}}, `{"a":[true,null],"b":1}`},
		{"raw text", json.RawMessage(`{ "b" : 1.0, "a" : {"d": 2, "c": "é"} }`), `{"a":{"c":"é","d":2},"b":1.0}`},
		{"empty", map[string]any{}, `{}`},
	}
	for _, c := range cases {
		got, err := workers.Encode(c.payload)
		if err != nil || got != c.want {
			t.Errorf("%s: Encode = %q, %v, want %q", c.name, got, err, c.want)
		}
	}
	for _, payload := range []any{[]any{1}, "text", nil, json.RawMessage(`[1]`), json.RawMessage(`{"a":`), map[string]any{"n": math.NaN()},
		map[string]any{"n": math.Inf(1)}} {
		if _, err := workers.Encode(payload); !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "", "")) {
			t.Errorf("Encode(%v) = %v, want invalid_params", payload, err)
		}
	}
	frame := len(`{"a":""}`)
	if text, err := workers.Encode(map[string]any{"a": strings.Repeat("x", workers.MaxPayload-frame)}); err != nil ||
		len(text) != workers.MaxPayload {
		t.Errorf("a payload of exactly MaxPayload bytes: Encode gave %d bytes, %v", len(text), err)
	}
	if _, err := workers.Encode(map[string]any{"a": strings.Repeat("x", workers.MaxPayload-frame+1)}); !errors.Is(err,
		fault.Refuse(fault.ReasonInvalidParams, "payload", "")) {
		t.Errorf("a payload one byte past MaxPayload: Encode = %v, want invalid_params for payload", err)
	}
	if _, err := workers.Encode(map[string]any{"a": strings.Repeat("é", (workers.MaxPayload-frame)/2+1)}); !errors.Is(err,
		fault.Refuse(fault.ReasonInvalidParams, "payload", "")) {
		t.Errorf("a payload past MaxPayload in UTF-8 bytes but not in characters: Encode = %v, want invalid_params", err)
	}
}

// TestDigestPinsTheReceiptFingerprint checks the receipt digest byte for byte, that it covers the session, the operation and every key
// as sent, that key order and spacing do not move it, and that an astral character and its split surrogate pair are two payloads.
func TestDigestPinsTheReceiptFingerprint(t *testing.T) {
	digest := func(session, operation string, payload any) string {
		t.Helper()
		encoded, err := workers.Encode(payload)
		if err != nil {
			t.Fatalf("Encode(%v): %v", payload, err)
		}
		sum, err := workers.Digest(session, operation, encoded)
		if err != nil {
			t.Fatalf("Digest(%q, %q, %q): %v", session, operation, encoded, err)
		}
		return sum
	}
	sum := sha256.Sum256([]byte(`{"payload":{"operation":"usage.main","payload":{"input_tokens":3}},"target":"sess-1"}`))
	if got, want := digest("sess-1", "usage.main", map[string]any{"input_tokens": int64(3)}), hex.EncodeToString(sum[:]); got != want {
		t.Errorf("Digest = %s, want %s", got, want)
	}
	base := digest("s", "usage.main", map[string]any{})
	for name, other := range map[string]string{
		"another session":           digest("t", "usage.main", map[string]any{}),
		"another operation":         digest("s", "usage.auxiliary", map[string]any{}),
		"a key holding its default": digest("s", "usage.main", map[string]any{"absolute": false}),
		"a key holding null":        digest("s", "usage.main", map[string]any{"model": nil}),
	} {
		if other == base {
			t.Errorf("%s has the digest of the empty payload", name)
		}
	}
	if digest("s", "o", json.RawMessage(`{"n":1}`)) == digest("s", "o", json.RawMessage(`{"n":1.0}`)) {
		t.Error("1 and 1.0 have one digest")
	}
	if digest("s", "o", json.RawMessage(`{ "b": 1, "a": [2, 3] }`)) != digest("s", "o", map[string]any{"a": []any{2, 3}, "b": 1}) {
		t.Error("key order or spacing moved the digest")
	}
	astral := digest("s", "o", map[string]any{"t": "😀"})
	// The JSON text of the pair as two escapes, with rune 92 for each backslash
	pair := strings.ReplaceAll(`{"t":"%ud83d%ude00"}`, "%", string(rune(92)))
	if escaped := digest("s", "o", json.RawMessage(pair)); escaped != astral {
		t.Error("an escaped surrogate pair in JSON text did not read as its astral character")
	}
	if split := digest("s", "o", map[string]any{"t": "\xed\xa0\xbd\xed\xb8\x80"}); split == astral {
		t.Error("a split surrogate pair has the digest of its astral character")
	}
	if _, err := workers.Digest("s", "o", `{"a":`); !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "payload", "")) {
		t.Errorf("Digest of text that is not JSON = %v, want invalid_params for payload", err)
	}
}

// TestAssignmentKey pins the key a publication receipt records its move under.
func TestAssignmentKey(t *testing.T) {
	if workers.AssignmentKey != "worker_assignment" {
		t.Errorf("AssignmentKey = %q, want worker_assignment", workers.AssignmentKey)
	}
}
