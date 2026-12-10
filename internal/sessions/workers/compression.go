package workers

import "context"

// Compression state operations on the receipt stream. Values are sent as floats
// in epoch seconds so resend digests match.
const (
	// OpLockAcquire acquires the session summary lock.
	OpLockAcquire = "compression.lock.acquire"
	// OpLockRenew extends the expiry of the current summary lock.
	OpLockRenew = "compression.lock.renew"
	// OpLockHolder returns the holder of the active summary lock.
	OpLockHolder = "compression.lock.holder"
	// OpCompressionCleanup deletes a summary lock owned on a session in the same conversation.
	OpCompressionCleanup = "compression.cleanup"
	// OpCooldownRecord records a summary failure cooldown.
	OpCooldownRecord = "compression.cooldown.record"
	// OpCooldownRestore restores a previously captured summary cooldown.
	OpCooldownRestore = "compression.cooldown.restore"
	// OpCooldownClear clears the summary failure cooldown.
	OpCooldownClear = "compression.cooldown.clear"
	// OpFallback sets the consecutive fallback summary count.
	OpFallback = "compression.fallback"
	// OpIneffective sets the count of summaries that freed too little context.
	OpIneffective = "compression.ineffective"
	// OpRecovery sets or clears the summary recovery deadline.
	OpRecovery = "compression.recovery"
	// OpWatermark reads the newest active message ID.
	OpWatermark = "compression.watermark"
	// OpReopen reopens a session closed by a summary without a continuation.
	OpReopen = "compression.reopen"
	// OpBoundary reads the conversation generation for the session chat.
	OpBoundary = "compression.boundary"
)

// CompressionOperations returns all compression state operations in the receipt stream.
func CompressionOperations() []string {
	return []string{OpLockAcquire, OpLockRenew, OpLockHolder, OpCompressionCleanup, OpCooldownRecord, OpCooldownRestore,
		OpCooldownClear, OpFallback, OpIneffective, OpRecovery, OpWatermark, OpReopen, OpBoundary}
}

// LeaseTTL is the default lease duration in seconds.
const LeaseTTL = 300.0

// Lease represents a summary lock or turn lease request. A zero TTL defaults to LeaseTTL.
// Invalid holders or TTLs outside 0.1 to 3600 seconds return invalid_params.
type Lease struct {
	Holder string
	TTL    float64
}

// Payload returns the wire map {"holder", "ttl_seconds"}, substituting LeaseTTL when TTL is zero.
func (l Lease) Payload() map[string]any {
	ttl := l.TTL
	if ttl == 0 {
		ttl = LeaseTTL
	}
	return map[string]any{"holder": l.Holder, "ttl_seconds": ttl}
}

// Cooldown is the payload for compression.cooldown.record. Until is a finite epoch-second
// deadline, and Error is an optional diagnostic.
type Cooldown struct {
	Until float64
	Error *string
}

// Payload returns the wire map with cooldown_until and error.
func (c Cooldown) Payload() map[string]any {
	return map[string]any{"cooldown_until": c.Until, "error": opOptional(c.Error)}
}

// Snapshot is the cooldown state captured before a summary attempt for restoration after failure.
type Snapshot struct {
	Exists bool
	Until  *float64
	Error  *string
}

// Payload returns the restore wire map under the snapshot key.
func (s Snapshot) Payload() map[string]any {
	return map[string]any{"snapshot": map[string]any{"session_exists": s.Exists, "cooldown_until": opOptional(s.Until),
		"error": opOptional(s.Error)}}
}

// Conflict messages returned by fault.CooldownRestoreRefused when a cooldown restore is rejected.
const (
	// CooldownAbsentText is returned when restoring a snapshot captured before the session existed.
	CooldownAbsentText = "The summary cooldown was captured before the session existed, so it was not restored onto the session."
	// CooldownMismatchText is returned when the restored cooldown does not match the snapshot.
	CooldownMismatchText = "The summary cooldown read back after the restore differs from the one written, so it was not restored."
)

// Peer identifies a chat for a conversation generation by routing key and surface label.
type Peer struct {
	Key, Source string
}

// Payload returns the wire map {"session_key", "source"}.
func (p Peer) Payload() map[string]any {
	return map[string]any{"session_key": p.Key, "source": p.Source}
}

// AcquireCompressionLock runs compression.lock.acquire and reports whether the execution owns the summary lock.
func AcquireCompressionLock(ctx context.Context, p Producer, lease Lease) (bool, error) {
	return opValue[bool](ctx, p, OpLockAcquire, lease.Payload())
}

// RenewCompressionLock runs compression.lock.renew to extend the holder's summary lock expiry and reports whether it existed.
func RenewCompressionLock(ctx context.Context, p Producer, lease Lease) (bool, error) {
	return opValue[bool](ctx, p, OpLockRenew, lease.Payload())
}

// CompressionLockHolder runs compression.lock.holder and returns the active lock holder, or an empty string if unlocked.
func CompressionLockHolder(ctx context.Context, p Producer) (string, error) {
	holder, err := opValue[*string](ctx, p, OpLockHolder, map[string]any{})
	return opDeref(holder), err
}

// CleanupCompressionLock runs compression.cleanup to delete holder's summary lock on target.
func CleanupCompressionLock(ctx context.Context, p Producer, target, holder string) error {
	return opVoid(ctx, p, OpCompressionCleanup, map[string]any{"target": target, "holder": holder})
}

// RecordCooldown runs compression.cooldown.record with cooldown.
func RecordCooldown(ctx context.Context, p Producer, cooldown Cooldown) error {
	return opVoid(ctx, p, OpCooldownRecord, cooldown.Payload())
}

// RestoreCooldown runs compression.cooldown.restore to write and verify snapshot, returning fault.CooldownRestoreRefused on mismatch.
func RestoreCooldown(ctx context.Context, p Producer, snapshot Snapshot) error {
	return opVoid(ctx, p, OpCooldownRestore, snapshot.Payload())
}

// ClearCooldown runs compression.cooldown.clear to reset the session cooldown and diagnostic.
func ClearCooldown(ctx context.Context, p Producer) error {
	return opVoid(ctx, p, OpCooldownClear, map[string]any{})
}

// SetFallbackStreak runs compression.fallback to set the consecutive fallback count.
func SetFallbackStreak(ctx context.Context, p Producer, streak int) error {
	return opVoid(ctx, p, OpFallback, map[string]any{"value": streak})
}

// SetIneffectiveCount runs compression.ineffective to set the ineffective summary count.
func SetIneffectiveCount(ctx context.Context, p Producer, count int) error {
	return opVoid(ctx, p, OpIneffective, map[string]any{"value": count})
}

// SetRecoveryDeadline runs compression.recovery to set the recovery deadline in epoch seconds, or nil to clear it.
func SetRecoveryDeadline(ctx context.Context, p Producer, deadline *float64) error {
	return opVoid(ctx, p, OpRecovery, map[string]any{"value": opOptional(deadline)})
}

// CompressionWatermark runs compression.watermark and returns the newest active message ID, or 0 if empty.
func CompressionWatermark(ctx context.Context, p Producer) (int64, error) {
	return opValue[int64](ctx, p, OpWatermark, map[string]any{})
}

// ReopenOrphanedCompression runs compression.reopen to clear the close timestamp on an orphaned summary session.
func ReopenOrphanedCompression(ctx context.Context, p Producer) (bool, error) {
	return opValue[bool](ctx, p, OpReopen, map[string]any{})
}

// CompressionBoundary runs compression.boundary and returns the conversation generation for peer and whether one exists.
func CompressionBoundary(ctx context.Context, p Producer, peer Peer) (int64, bool, error) {
	generation, err := opValue[*int64](ctx, p, OpBoundary, peer.Payload())
	if err != nil || generation == nil {
		return 0, false, err
	}
	return *generation, true, nil
}
