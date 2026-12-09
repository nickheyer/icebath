package workers

import "context"

// The compression state operations of the receipt stream. Each one writes the state the owner's own verbs read: the summary lock of
// the coordination ledger, the failure cooldown and the counters on the session row, and the active messages. Values go in as sent,
// epoch seconds as floats, so the digest of a resend matches the first one. Each runs inside the receipt transaction after the fences
// and the replay, so a payload check refuses with invalid_params only once the fences have passed.
const (
	// OpLockAcquire takes the summary lock of the session
	OpLockAcquire = "compression.lock.acquire"
	// OpLockRenew moves the expiry of the summary lock the holder has
	OpLockRenew = "compression.lock.renew"
	// OpLockHolder reads the holder of the unexpired summary lock
	OpLockHolder = "compression.lock.holder"
	// OpCompressionCleanup deletes the summary lock a holder has on a session of the same conversation
	OpCompressionCleanup = "compression.cleanup"
	// OpCooldownRecord records a summary failure cooldown
	OpCooldownRecord = "compression.cooldown.record"
	// OpCooldownRestore writes back a cooldown captured before a summary attempt
	OpCooldownRestore = "compression.cooldown.restore"
	// OpCooldownClear clears the cooldown
	OpCooldownClear = "compression.cooldown.clear"
	// OpFallback sets the count of summaries in a row that fell back
	OpFallback = "compression.fallback"
	// OpIneffective sets the count of summaries that freed too little
	OpIneffective = "compression.ineffective"
	// OpRecovery sets or disarms the summary recovery deadline
	OpRecovery = "compression.recovery"
	// OpWatermark reads the newest active message id
	OpWatermark = "compression.watermark"
	// OpReopen reopens a session a summary closed and never continued
	OpReopen = "compression.reopen"
	// OpBoundary reads the conversation generation of the session's chat
	OpBoundary = "compression.boundary"
)

// CompressionOperations returns every compression state operation of the receipt stream, the closed family a store runs for the typed
// verbs in this file.
func CompressionOperations() []string {
	return []string{OpLockAcquire, OpLockRenew, OpLockHolder, OpCompressionCleanup, OpCooldownRecord, OpCooldownRestore,
		OpCooldownClear, OpFallback, OpIneffective, OpRecovery, OpWatermark, OpReopen, OpBoundary}
}

// LeaseTTL is the lease length in seconds that a lease request takes when its caller names none, such as a Lease with no TTL.
const LeaseTTL = 300.0

// Lease is one lease request, a summary lock or a turn lease: Holder names who holds it, and TTL is how long it lasts in seconds, as
// sent. A zero TTL asks for LeaseTTL. The store refuses a holder that is empty or longer than 1024 characters, and a TTL outside 0.1
// to 3600 seconds, as invalid_params.
type Lease struct {
	Holder string
	TTL    float64
}

// Payload returns the lease as the wire carries it, {"holder", "ttl_seconds"}, with LeaseTTL in place of a zero TTL.
func (l Lease) Payload() map[string]any {
	ttl := l.TTL
	if ttl == 0 {
		ttl = LeaseTTL
	}
	return map[string]any{"holder": l.Holder, "ttl_seconds": ttl}
}

// Cooldown is the payload of compression.cooldown.record: Until is the deadline in epoch seconds, any finite number, and Error the
// latest diagnostic, nil for none. The stored deadline becomes the later of the stored one and Until, and the diagnostic is always
// replaced.
type Cooldown struct {
	Until float64
	Error *string
}

// Payload returns the cooldown as the wire carries it, with cooldown_until and error always present.
func (c Cooldown) Payload() map[string]any {
	return map[string]any{"cooldown_until": c.Until, "error": opOptional(c.Error)}
}

// Snapshot is the cooldown an execution captured before a summary attempt, which it writes back after a failed one. Exists tells
// whether the session row existed at capture, Until is the deadline then and Error the diagnostic then, nil for none.
type Snapshot struct {
	Exists bool
	Until  *float64
	Error  *string
}

// Payload returns the restore payload as the wire carries it, {"snapshot": {"session_exists", "cooldown_until", "error"}}, each inner
// key always present.
func (s Snapshot) Payload() map[string]any {
	return map[string]any{"snapshot": map[string]any{"session_exists": s.Exists, "cooldown_until": opOptional(s.Until),
		"error": opOptional(s.Error)}}
}

// The sentences of the *fault.Conflict that fault.CooldownRestoreRefused makes for a restore the store refused. Nothing was written
// for either
const (
	// CooldownAbsentText refuses a snapshot captured when the session row did not exist, which would write a cooldown onto a session
	// that exists now
	CooldownAbsentText = "The summary cooldown was captured before the session existed, so it was not restored onto the session."
	// CooldownMismatchText refuses a restore whose read back differs from the snapshot written
	CooldownMismatchText = "The summary cooldown read back after the restore differs from the one written, so it was not restored."
)

// Peer is the chat a conversation generation belongs to: Key is the session routing key and Source the surface label.
type Peer struct {
	Key, Source string
}

// Payload returns the peer as the wire carries it, {"session_key", "source"}.
func (p Peer) Payload() map[string]any {
	return map[string]any{"session_key": p.Key, "source": p.Source}
}

// AcquireCompressionLock runs compression.lock.acquire with the lease payload and answers whether the execution holds the summary lock
// of its session until now plus the TTL. An expired lock, or one whose holder is a process that is gone, is taken over. A live lock of
// the same holder answers true and keeps its expiry, and a live lock of another holder answers false. The lock is the one the
// coordination ledger serves to the owner's own summaries.
func AcquireCompressionLock(ctx context.Context, p Producer, lease Lease) (bool, error) {
	return opValue[bool](ctx, p, OpLockAcquire, lease.Payload())
}

// RenewCompressionLock runs compression.lock.renew with the lease payload: the expiry of the lock the holder has moves to now plus the
// TTL, expired or not, and it answers whether such a lock was there.
func RenewCompressionLock(ctx context.Context, p Producer, lease Lease) (bool, error) {
	return opValue[bool](ctx, p, OpLockRenew, lease.Payload())
}

// CompressionLockHolder runs compression.lock.holder with {} and answers the holder of the unexpired summary lock, or an empty string
// when there is none. A replay answers the holder recorded then.
func CompressionLockHolder(ctx context.Context, p Producer) (string, error) {
	holder, err := opValue[*string](ctx, p, OpLockHolder, map[string]any{})
	return opDeref(holder), err
}

// CleanupCompressionLock runs compression.cleanup with {"target", "holder"}: the summary lock holder has on target is deleted. The
// store refuses a target the execution cannot read, one outside its session's lineage from root to tip and its compression chain, and
// a target whose turn lease key differs from its session's, as permission_denied.
func CleanupCompressionLock(ctx context.Context, p Producer, target, holder string) error {
	return opVoid(ctx, p, OpCompressionCleanup, map[string]any{"target": target, "holder": holder})
}

// RecordCooldown runs compression.cooldown.record with the cooldown payload.
func RecordCooldown(ctx context.Context, p Producer, cooldown Cooldown) error {
	return opVoid(ctx, p, OpCooldownRecord, cooldown.Payload())
}

// RestoreCooldown runs compression.cooldown.restore with the snapshot payload: the deadline and the diagnostic are written as captured,
// then read back. A snapshot captured without a session row, or a read back that differs, is fault.CooldownRestoreRefused on the
// session, with CooldownAbsentText or CooldownMismatchText, and the store writes nothing.
func RestoreCooldown(ctx context.Context, p Producer, snapshot Snapshot) error {
	return opVoid(ctx, p, OpCooldownRestore, snapshot.Payload())
}

// ClearCooldown runs compression.cooldown.clear with {}, the restore of a snapshot with the row present and no deadline or
// diagnostic.
func ClearCooldown(ctx context.Context, p Producer) error {
	return opVoid(ctx, p, OpCooldownClear, map[string]any{})
}

// SetFallbackStreak runs compression.fallback with {"value"}: the count of summaries in a row that fell back becomes streak. The store
// refuses a negative count as invalid_params.
func SetFallbackStreak(ctx context.Context, p Producer, streak int) error {
	return opVoid(ctx, p, OpFallback, map[string]any{"value": streak})
}

// SetIneffectiveCount runs compression.ineffective with {"value"}: the count of summaries that freed too little becomes count. The
// store refuses a negative count as invalid_params.
func SetIneffectiveCount(ctx context.Context, p Producer, count int) error {
	return opVoid(ctx, p, OpIneffective, map[string]any{"value": count})
}

// SetRecoveryDeadline runs compression.recovery with {"value"}: the summary recovery deadline becomes deadline in epoch seconds, as
// sent, and nil disarms it.
func SetRecoveryDeadline(ctx context.Context, p Producer, deadline *float64) error {
	return opVoid(ctx, p, OpRecovery, map[string]any{"value": opOptional(deadline)})
}

// CompressionWatermark runs compression.watermark with {} and answers the newest active message id of the session, 0 when it has
// none. A replay answers the watermark recorded then.
func CompressionWatermark(ctx context.Context, p Producer) (int64, error) {
	return opValue[int64](ctx, p, OpWatermark, map[string]any{})
}

// ReopenOrphanedCompression runs compression.reopen with {}: a session a summary ended clears its end stamp when no continuation
// came from it and no live summary lock is on it, and an expired lock row is deleted on the way. It answers false and changes nothing
// for a session that a summary did not end, one with a continuation, and one with a live lock.
func ReopenOrphanedCompression(ctx context.Context, p Producer) (bool, error) {
	return opValue[bool](ctx, p, OpReopen, map[string]any{})
}

// CompressionBoundary runs compression.boundary with the peer payload and answers the conversation generation of the peer and true,
// or false when the peer has none. The store refuses a peer other than the session's own stored routing key and surface label as
// permission_denied.
func CompressionBoundary(ctx context.Context, p Producer, peer Peer) (int64, bool, error) {
	generation, err := opValue[*int64](ctx, p, OpBoundary, peer.Payload())
	if err != nil || generation == nil {
		return 0, false, err
	}
	return *generation, true, nil
}
