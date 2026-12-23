package workers_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
)

// TestIdentCheckRefusesSequencesBelowOne verifies Ident.Check sequence validation and Ident.Fence.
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

// TestEncodeGivesTheCanonicalObject checks Encode canonicalization, object enforcement, and UTF-8 MaxPayload limits.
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
		t.Errorf("exact MaxPayload Encode = %d bytes (err=%v), want %d", len(text), err, workers.MaxPayload)
	}
	if _, err := workers.Encode(map[string]any{"a": strings.Repeat("x", workers.MaxPayload-frame+1)}); !errors.Is(err,
		fault.Refuse(fault.ReasonInvalidParams, "payload", "")) {
		t.Errorf("MaxPayload+1 Encode = %v, want invalid_params for payload", err)
	}
	if _, err := workers.Encode(map[string]any{"a": strings.Repeat("é", (workers.MaxPayload-frame)/2+1)}); !errors.Is(err,
		fault.Refuse(fault.ReasonInvalidParams, "payload", "")) {
		t.Errorf("multi-byte overflow Encode = %v, want invalid_params", err)
	}
}

// TestDigestPinsTheReceiptFingerprint checks Digest stability, key-order invariance, and distinct surrogate handling.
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
		"different session":   digest("t", "usage.main", map[string]any{}),
		"different operation": digest("s", "usage.auxiliary", map[string]any{}),
		"explicit false":      digest("s", "usage.main", map[string]any{"absolute": false}),
		"explicit null":       digest("s", "usage.main", map[string]any{"model": nil}),
	} {
		if other == base {
			t.Errorf("%s matched empty payload digest", name)
		}
	}
	if digest("s", "o", json.RawMessage(`{"n":1}`)) == digest("s", "o", json.RawMessage(`{"n":1.0}`)) {
		t.Error("1 and 1.0 produced identical digests")
	}
	if digest("s", "o", json.RawMessage(`{ "b": 1, "a": [2, 3] }`)) != digest("s", "o", map[string]any{"a": []any{2, 3}, "b": 1}) {
		t.Error("key order or whitespace changed the digest")
	}
	astral := digest("s", "o", map[string]any{"t": "😀"})
	// Escaped UTF-16 surrogate pair in JSON text (rune 92 is backslash).
	pair := strings.ReplaceAll(`{"t":"%ud83d%ude00"}`, "%", string(rune(92)))
	if escaped := digest("s", "o", json.RawMessage(pair)); escaped != astral {
		t.Error("escaped surrogate pair did not decode to astral scalar")
	}
	if split := digest("s", "o", map[string]any{"t": "\xed\xa0\xbd\xed\xb8\x80"}); split == astral {
		t.Error("split surrogate pair produced same digest as astral scalar")
	}
	if _, err := workers.Digest("s", "o", `{"a":`); !errors.Is(err, fault.Refuse(fault.ReasonInvalidParams, "payload", "")) {
		t.Errorf("invalid JSON Digest = %v, want invalid_params for payload", err)
	}
}

// TestAssignmentKey pins AssignmentKey to worker_assignment.
func TestAssignmentKey(t *testing.T) {
	if workers.AssignmentKey != "worker_assignment" {
		t.Errorf("AssignmentKey = %q, want worker_assignment", workers.AssignmentKey)
	}
}
