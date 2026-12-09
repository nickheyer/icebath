package workers

import (
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// TestCompressionVerbsSendTheProducerPayload checks that each compression state verb sends its operation with the payload the wire
// carries, key for key in the canonical encoding, with lease times, deadlines and counters in their Python form, and reads its answer
// back.
func TestCompressionVerbsSendTheProducerPayload(t *testing.T) {
	ctx := t.Context()
	checkProduced(t, []producedCase{
		{"lock acquire", func(p Producer) (any, error) {
			return AcquireCompressionLock(ctx, p, Lease{Holder: "compression-holder-a", TTL: 300})
		}, `{"value":true}`, OpLockAcquire, `{"holder":"compression-holder-a","ttl_seconds":300.0}`, true},
		{"lock acquire at the default lease time", func(p Producer) (any, error) {
			return AcquireCompressionLock(ctx, p, Lease{Holder: "h"})
		}, `{"value":false}`, OpLockAcquire, `{"holder":"h","ttl_seconds":300.0}`, false},
		{"lock renew", func(p Producer) (any, error) { return RenewCompressionLock(ctx, p, Lease{Holder: "h", TTL: 60}) },
			`{"value":true}`, OpLockRenew, `{"holder":"h","ttl_seconds":60.0}`, true},
		{"lock renew of a short lease", func(p Producer) (any, error) { return RenewCompressionLock(ctx, p, Lease{Holder: "h", TTL: 0.3}) },
			`{"value":false}`, OpLockRenew, `{"holder":"h","ttl_seconds":0.3}`, false},
		{"lock holder", func(p Producer) (any, error) { return CompressionLockHolder(ctx, p) },
			`{"value":"compression-holder-a"}`, OpLockHolder, `{}`, "compression-holder-a"},
		{"lock holder of no lock", func(p Producer) (any, error) { return CompressionLockHolder(ctx, p) },
			`{"value":null}`, OpLockHolder, `{}`, ""},
		{"cleanup", func(p Producer) (any, error) { return nil, CleanupCompressionLock(ctx, p, "sess-worker-cont", "h") },
			`{"value":null}`, OpCompressionCleanup, `{"holder":"h","target":"sess-worker-cont"}`, nil},
		{"cooldown record", func(p Producer) (any, error) {
			return nil, RecordCooldown(ctx, p, Cooldown{Until: 2_000_000_000, Error: pointTo("e1")})
		}, `{"value":null}`, OpCooldownRecord, `{"cooldown_until":2000000000.0,"error":"e1"}`, nil},
		{"cooldown record without a diagnostic", func(p Producer) (any, error) { return nil, RecordCooldown(ctx, p, Cooldown{Until: -1}) },
			`{"value":null}`, OpCooldownRecord, `{"cooldown_until":-1.0,"error":null}`, nil},
		{"cooldown restore", func(p Producer) (any, error) {
			return nil, RestoreCooldown(ctx, p, Snapshot{Exists: true, Until: pointTo(1_900_000_000.0), Error: pointTo("restored")})
		}, `{"value":null}`, OpCooldownRestore,
			`{"snapshot":{"cooldown_until":1900000000.0,"error":"restored","session_exists":true}}`, nil},
		{"cooldown restore of an absent row", func(p Producer) (any, error) { return nil, RestoreCooldown(ctx, p, Snapshot{}) },
			`{"value":null}`, OpCooldownRestore, `{"snapshot":{"cooldown_until":null,"error":null,"session_exists":false}}`, nil},
		{"cooldown restore far ahead", func(p Producer) (any, error) {
			return nil, RestoreCooldown(ctx, p, Snapshot{Exists: true, Until: pointTo(2e11)})
		}, `{"value":null}`, OpCooldownRestore, `{"snapshot":{"cooldown_until":200000000000.0,"error":null,"session_exists":true}}`, nil},
		{"cooldown clear", func(p Producer) (any, error) { return nil, ClearCooldown(ctx, p) },
			`{"value":null}`, OpCooldownClear, `{}`, nil},
		{"fallback streak", func(p Producer) (any, error) { return nil, SetFallbackStreak(ctx, p, 3) },
			`{"value":null}`, OpFallback, `{"value":3}`, nil},
		{"ineffective count", func(p Producer) (any, error) { return nil, SetIneffectiveCount(ctx, p, 2) },
			`{"value":null}`, OpIneffective, `{"value":2}`, nil},
		{"recovery deadline", func(p Producer) (any, error) { return nil, SetRecoveryDeadline(ctx, p, pointTo(-5.0)) },
			`{"value":null}`, OpRecovery, `{"value":-5.0}`, nil},
		{"recovery disarmed", func(p Producer) (any, error) { return nil, SetRecoveryDeadline(ctx, p, nil) },
			`{"value":null}`, OpRecovery, `{"value":null}`, nil},
		{"watermark", func(p Producer) (any, error) { return CompressionWatermark(ctx, p) },
			`{"value":42}`, OpWatermark, `{}`, int64(42)},
		{"watermark of no message", func(p Producer) (any, error) { return CompressionWatermark(ctx, p) },
			`{"value":0}`, OpWatermark, `{}`, int64(0)},
		{"reopen", func(p Producer) (any, error) { return ReopenOrphanedCompression(ctx, p) },
			`{"value":true}`, OpReopen, `{}`, true},
		{"boundary", func(p Producer) (any, error) {
			generation, ok, err := CompressionBoundary(ctx, p, Peer{Key: "agent:main:telegram:dm:1", Source: "telegram"})
			return []any{generation, ok}, err
		}, `{"value":2}`, OpBoundary, `{"session_key":"agent:main:telegram:dm:1","source":"telegram"}`, []any{int64(2), true}},
		{"boundary of a chat with none", func(p Producer) (any, error) {
			generation, ok, err := CompressionBoundary(ctx, p, Peer{Key: "k", Source: "api"})
			return []any{generation, ok}, err
		}, `{"value":null}`, OpBoundary, `{"session_key":"k","source":"api"}`, []any{int64(0), false}},
	})
}

// TestCompressionVerbsRefuseUnreadableAnswers checks that a compression answer without its value key, or with a value of another type,
// is a permanent store failure.
func TestCompressionVerbsRefuseUnreadableAnswers(t *testing.T) {
	ctx := t.Context()
	calls := map[string]func(p Producer) error{
		"acquire":   func(p Producer) error { _, err := AcquireCompressionLock(ctx, p, Lease{Holder: "h"}); return err },
		"holder":    func(p Producer) error { _, err := CompressionLockHolder(ctx, p); return err },
		"record":    func(p Producer) error { return RecordCooldown(ctx, p, Cooldown{Until: 1}) },
		"watermark": func(p Producer) error { _, err := CompressionWatermark(ctx, p); return err },
		"boundary": func(p Producer) error {
			_, _, err := CompressionBoundary(ctx, p, Peer{Key: "k", Source: "s"})
			return err
		},
	}
	cases := []struct{ call, answer string }{
		{"acquire", `{}`}, {"acquire", `{"value":null}`}, {"acquire", `{"value":"true"}`}, {"holder", `{"value":7}`},
		{"record", `{"released":true}`}, {"watermark", `{"value":null}`}, {"watermark", `{"value":1.5}`},
		{"boundary", `{"value":"2"}`}, {"boundary", `{"retired":true}`},
	}
	for _, c := range cases {
		err := calls[c.call](&producerLog{answers: []string{c.answer}})
		if !errors.Is(err, fault.ErrPermanent) {
			t.Errorf("%s with the answer %s = %v, want a permanent store failure", c.call, c.answer, err)
		}
	}
}

// TestCompressionPayloadWithoutJSONFormIsRefusedUnsent checks that a deadline or lease time with no JSON form is an invalid_params
// refusal before anything is sent, so the stream keeps its next sequence free.
func TestCompressionPayloadWithoutJSONFormIsRefusedUnsent(t *testing.T) {
	ctx := t.Context()
	log := &producerLog{}
	invalid := fault.Refuse(fault.ReasonInvalidParams, "", "")
	if err := RecordCooldown(ctx, log, Cooldown{Until: math.NaN()}); !errors.Is(err, invalid) {
		t.Errorf("RecordCooldown at NaN = %v, want invalid_params", err)
	}
	if err := RestoreCooldown(ctx, log, Snapshot{Exists: true, Until: pointTo(math.Inf(1))}); !errors.Is(err, invalid) {
		t.Errorf("RestoreCooldown at an infinity = %v, want invalid_params", err)
	}
	if _, err := AcquireCompressionLock(ctx, log, Lease{Holder: "h", TTL: math.Inf(1)}); !errors.Is(err, invalid) {
		t.Errorf("AcquireCompressionLock for an infinite lease = %v, want invalid_params", err)
	}
	if err := SetRecoveryDeadline(ctx, log, pointTo(math.NaN())); !errors.Is(err, invalid) {
		t.Errorf("SetRecoveryDeadline at NaN = %v, want invalid_params", err)
	}
	if len(log.writes) != 0 {
		t.Errorf("the refused payloads sent %q, want nothing sent", log.writes)
	}
}

// TestCompressionVerbsPassRefusalsOn checks that a refusal from the stream comes back unchanged, the restore refusal on the session
// included.
func TestCompressionVerbsPassRefusalsOn(t *testing.T) {
	ctx := t.Context()
	refused := fault.CooldownRestoreRefused("sess-a", CooldownAbsentText)
	err := RestoreCooldown(ctx, &producerLog{refusal: refused}, Snapshot{})
	if !errors.Is(err, fault.ErrCooldownRestoreRefused) || err.Error() != CooldownAbsentText {
		t.Errorf("RestoreCooldown on a refused restore = %v, want the cooldown restore refusal with its text", err)
	}
	stale := &producerLog{refusal: &fault.Stale{Kind: fault.StaleEpoch}}
	if _, err := ReopenOrphanedCompression(ctx, stale); !errors.Is(err, fault.ErrStaleEpoch) {
		t.Errorf("ReopenOrphanedCompression on a stale epoch = %v, want stale_epoch", err)
	}
}

// TestCompressionOperationsAreOneClosedFamily checks that the compression family names each operation once and only compression
// operations, and that the refusal texts are sentences.
func TestCompressionOperationsAreOneClosedFamily(t *testing.T) {
	ops := CompressionOperations()
	if len(ops) != 13 {
		t.Errorf("CompressionOperations has %d operations, want 13", len(ops))
	}
	seen := map[string]bool{}
	for _, op := range ops {
		if seen[op] {
			t.Errorf("CompressionOperations names %s twice", op)
		}
		seen[op] = true
		if !strings.HasPrefix(op, "compression.") {
			t.Errorf("CompressionOperations names %s, which is not a compression operation", op)
		}
	}
	for _, text := range []string{CooldownAbsentText, CooldownMismatchText} {
		if !strings.HasSuffix(text, ".") || text == "" {
			t.Errorf("the refusal text %q is not a sentence", text)
		}
	}
}
