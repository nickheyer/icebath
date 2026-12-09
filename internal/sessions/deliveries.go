package sessions

import (
	"context"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// Deliveries keeps the delivery obligations: the final replies owed to chats. The gateway records each reply before it sends it, marks it
// while the send runs and once the chat app took or refused it, and the sweeps take up a reply that a crash, a reconnect or a refused
// send left owed. Each verb is one transaction or one read that waits at most authority.LedgerPatience for the store, and every process
// that opens the store sees the same rows.
//
// The owner of an obligation is the process key of the process that recorded or claimed it, and every verb that stamps an owner stamps
// the key of this process. A row with no owner is a reply that a stopped process left behind, which the boot sweep takes up as the row of
// a process that is gone. A process without a key stamps nothing and finds no row of its own. A sweep abandons a row that spent
// authority.ObligationMaxAttempts sends or was recorded more than authority.ObligationStaleAfter before the sweep, and no sweep sends an
// abandoned row again.
type Deliveries interface {
	// Record records the obligation before its first send: pending, no attempt spent, owned by this process and stamped now. It replaces
	// an earlier row with the same id, so recording the same reply again starts it over. An empty thread is stored as none, and the
	// profile the way authority.ObligationProfile returns it. The same write prunes the table: the delivered and abandoned rows not
	// updated within authority.ObligationRetention go, and past authority.ObligationMaxRows rows the oldest updated go, delivered ones
	// first, then abandoned ones, then the rest. An id, session key, chat app or chat that authority.Identity refuses is an invalid_params
	// refusal for the field obligation_id, session_key, platform or chat_id, and a process without a key is refused with ErrNoProcess,
	// both before the write.
	Record(ctx context.Context, obligation authority.Obligation) error
	// RecordCrashLeft records a reply that a stopped process saved to its session but never recorded: attempting, with no owner and no
	// attempt spent, so the boot sweep sends it once with a marker, because the chat may show it already. It writes nothing when a row
	// with the id exists, or when a row with the same session key and content was recorded at or after since, so a second call for the
	// same reply changes nothing. A zero since counts every row with that session key and content. Its refusals are those of Record,
	// without the process check.
	RecordCrashLeft(ctx context.Context, obligation authority.Obligation, since time.Time) error
	// MarkAttempting marks the obligation attempting while its send runs, clears its error and stamps it now, whoever owns it. An id
	// that authority.Identity refuses is an invalid_params refusal for the field obligation_id before the write.
	MarkAttempting(ctx context.Context, id string) error
	// MarkDelivered marks the obligation delivered once the chat app took the reply, clears its error and stamps it now, whoever owns
	// it. Its refusal is that of MarkAttempting.
	MarkDelivered(ctx context.Context, id string) error
	// MarkFailed marks the obligation failed with the error of its send, stored the way authority.ObligationError returns it and as none
	// when that is empty, and stamps it now, whoever owns it. Its refusal is that of MarkAttempting.
	MarkFailed(ctx context.Context, id, failure string) error
	// ReleaseRuntimeClaim gives back a claim of Retry whose send never started: an attempting row of this process becomes failed again
	// with failure as its error, stored the way MarkFailed stores it, with the attempt of the claim refunded, never below zero, and
	// stamped now. It answers whether it did. A process without a key answers false without touching the store. Its refusal is that of
	// MarkAttempting.
	ReleaseRuntimeClaim(ctx context.Context, id, failure string) (bool, error)
	// Owners returns the distinct owners of the obligations still owed, pending, attempting or failed, sorted, with an empty string for
	// the rows no process owns. The caller judges each with the running registry and hands the gone ones to Recover.
	Owners(ctx context.Context) ([]string, error)
	// Recover is the boot sweep, in one write over the owed rows, the oldest recorded first. A row whose owner lives is skipped: each row
	// of this process, and each row whose owner is not in sweep.Dead. A row that spent authority.ObligationMaxAttempts sends, or was
	// recorded more than authority.ObligationStaleAfter before sweep.Now, is abandoned before the filters run. A row that sweep.Reaches
	// leaves out stays as it is, so no attempt is spent on a send that cannot happen. A failed row that a flood refused, while sweep.Now
	// is before authority.FloodNotBefore of its updated time and error, is adopted: this process owns it from then on, it spends no
	// attempt and keeps its state, error and updated time, and it comes back with Adopted and NotBefore set, to be sent once the wait is
	// over. Every other row is claimed: this process owns it, it becomes attempting with one more attempt spent and is stamped, and a
	// flood row loses its error. A claim needs a marker unless the row was pending with no attempt spent, and its marker is
	// authority.ObligationFloodMarker for a flood row, and empty otherwise, where the send starts with authority.ObligationRestartMarker.
	// Every returned row carries the error it had before the sweep. A process without a key is refused with ErrNoProcess before the
	// write.
	Recover(ctx context.Context, sweep DeliverySweep) ([]authority.ClaimedObligation, error)
	// RetryCandidates returns the failed obligations of this process on the chat app with the profile, compared the way
	// authority.ObligationProfile returns it, the oldest recorded first. They are the candidates of Retry, each with the updated time,
	// error and attempts that Retry compares. A chat app that authority.Identity refuses is an invalid_params refusal for the field
	// platform, and a process without a key reads nothing without touching the store.
	RetryCandidates(ctx context.Context, platform, profile string) ([]authority.RetryCandidate, error)
	// Retry is the runtime sweep of one app connection, in one write over due in its order. An item is taken up only while its row is
	// still failed, on the chat app with the profile, owned by this process, and has the updated time, error and attempts of the
	// candidate the item came from. Such a row that spent authority.ObligationMaxAttempts sends, or was recorded more than
	// authority.ObligationStaleAfter before now, is abandoned. A row whose NotBefore lies after now stays as it is. Every other row is
	// claimed: it becomes attempting with one more attempt spent, loses its error and is stamped, and comes back with Runtime set, the
	// error it had, and always a marker, authority.ObligationFloodMarker for a flood error and authority.ObligationReconnectedMarker for
	// any other. A zero now is the clock of the store, and no due items write nothing. Its refusal is that of RetryCandidates, and a
	// process without a key returns nothing without touching the store.
	Retry(ctx context.Context, platform, profile string, now time.Time, due []authority.RetryDue) ([]authority.ClaimedObligation, error)
	// Failed returns the failed obligations of this process, the oldest recorded first, from which the retry timers learn when each app
	// connection has a reply to send again. A process without a key reads nothing without touching the store.
	Failed(ctx context.Context) ([]authority.FailedObligation, error)
}

// DeliverySweep is what the caller of the boot sweep decided before it: the time of the sweep, the owners that are gone, and the app
// connections this process can send on.
type DeliverySweep struct {
	// Now is the time of the sweep, the clock of the store when zero
	Now time.Time
	// Dead lists the owners whose processes are gone, as the caller judged the owners that Owners returned. A row with no owner counts as
	// gone without being listed, and the key of this process never does
	Dead []string
	// Platforms lists the chat apps this process can send on. Nil reaches every chat app, and an empty list reaches none
	Platforms []string
	// Targets lists the app connections this process can send on. Nil reaches every connection, and an empty list reaches none. Every
	// profile of one store shares the table, so a process that runs the connections of some profiles only lists them here
	Targets []DeliveryTarget
}

// DeliveryTarget is an app connection the boot sweep may send on: the chat app and the profile of the connection, compared the way
// authority.ObligationProfile returns it.
type DeliveryTarget struct {
	Platform string
	Profile  string
}

// Gone reports whether the sweep counts the owner of a row as gone: an empty owner, which no process is, or an owner in Dead. The store
// also keeps the rows of its own process out of the sweep.
func (s DeliverySweep) Gone(owner string) bool {
	return owner == "" || slices.Contains(s.Dead, owner)
}

// Reaches reports whether this process can send a row of the chat app with the profile: the chat app is in Platforms and the pair is in
// Targets, each list reaching everything when it is nil.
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
