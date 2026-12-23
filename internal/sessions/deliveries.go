package sessions

import (
	"context"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
)

// Deliveries tracks pending chat delivery obligations across processes with bounded lock wait (authority.LedgerPatience).
// Rows are owned by process key; unowned rows or rows owned by dead processes are recovered on startup, and rows exceeding authority.ObligationMaxAttempts or authority.ObligationStaleAfter are abandoned.
type Deliveries interface {
	// Record inserts or resets a pending delivery obligation owned by this process and prunes expired or excess rows.
	// Validates obligation fields and requires a process key (ErrNoProcess).
	Record(ctx context.Context, obligation authority.Obligation) error
	// RecordCrashLeft records an unowned attempting obligation for a reply persisted before a crash, skipping if the ID or a matching session key and content already exists since the given time.
	RecordCrashLeft(ctx context.Context, obligation authority.Obligation, since time.Time) error
	// MarkAttempting marks the obligation as attempting, clears its error, and updates its timestamp regardless of owner.
	MarkAttempting(ctx context.Context, id string) error
	// MarkDelivered marks the obligation as delivered, clears its error, and updates its timestamp regardless of owner.
	MarkDelivered(ctx context.Context, id string) error
	// MarkFailed marks the obligation as failed with failure (normalized via authority.ObligationError) and updates its timestamp regardless of owner.
	MarkFailed(ctx context.Context, id, failure string) error
	// ReleaseRuntimeClaim reverts an attempting obligation owned by this process back to failed, refunding the claim attempt (minimum 0) and recording failure.
	ReleaseRuntimeClaim(ctx context.Context, id, failure string) (bool, error)
	// Owners returns sorted distinct owner keys for all pending, attempting, or failed obligations ("" for unowned rows).
	Owners(ctx context.Context) ([]string, error)
	// Recover runs the startup recovery sweep across dead or unowned reachable obligations (oldest first), abandoning expired rows, adopting active flood-backoff rows, and claiming ready rows for this process.
	Recover(ctx context.Context, sweep DeliverySweep) ([]authority.ClaimedObligation, error)
	// RetryCandidates returns failed obligations owned by this process for platform and profile (oldest first) for retry evaluation.
	RetryCandidates(ctx context.Context, platform, profile string) ([]authority.RetryCandidate, error)
	// Retry claims due failed obligations owned by this process for platform and profile when their stored state still matches due, abandoning expired rows.
	Retry(ctx context.Context, platform, profile string, now time.Time, due []authority.RetryDue) ([]authority.ClaimedObligation, error)
	// Failed returns all failed obligations owned by this process (oldest first) for scheduling retry timers.
	Failed(ctx context.Context) ([]authority.FailedObligation, error)
}

// DeliverySweep configures a startup recovery sweep.
type DeliverySweep struct {
	// Now is the reference sweep timestamp (defaults to store clock when zero).
	Now time.Time
	// Dead lists dead owner process keys with obligations eligible for recovery.
	Dead []string
	// Platforms restricts recovery to listed chat platforms (nil allows all; empty allows none).
	Platforms []string
	// Targets restricts recovery to listed platform/profile pairs (nil allows all; empty allows none).
	Targets []DeliveryTarget
}

// DeliveryTarget identifies a platform and profile connection available to send deliveries.
type DeliveryTarget struct {
	Platform string
	Profile  string
}

// Gone reports whether owner is empty or listed in Dead.
func (s DeliverySweep) Gone(owner string) bool {
	return owner == "" || slices.Contains(s.Dead, owner)
}

// Reaches reports whether this process can send deliveries for platform and profile.
func (s DeliverySweep) Reaches(platform, profile string) bool {
	if s.Platforms != nil && !slices.Contains(s.Platforms, platform) {
		return false
	}
	if s.Targets == nil {
		return true
	}
	profile = authority.ObligationProfile(profile)
	return slices.ContainsFunc(s.Targets, func(target DeliveryTarget) bool {
		return target.Platform == platform && authority.ObligationProfile(target.Profile) == profile
	})
}
