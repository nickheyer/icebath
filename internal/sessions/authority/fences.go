package authority

import (
	"strconv"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// The three counters below fence runtime ownership. The store mints every value, callers pass each value back verbatim and compare
// values only for equality, and the store refuses a write with a stale value through a *fault.Stale.

// Epoch identifies one icebath process during one run on one open store file. The store numbers epochs from 1 and never issues a number
// twice, also after it prunes a retired epoch. A fenced write carries the epoch its process began, and the store refuses it as
// stale_epoch once that epoch is retired or another process holds the row.
type Epoch int64

// String returns e in decimal.
func (e Epoch) String() string { return strconv.FormatInt(int64(e), 10) }

// Revision counts the committed runtime changes to one session: each receipted mutation command and each receipt that changes the
// session moves it forward by one, and reads never move it. A mutation request carries the revision its caller read, and the store
// refuses it as revision_conflict when the session moved past that revision.
type Revision int64

// String returns r in decimal.
func (r Revision) String() string { return strconv.FormatInt(int64(r), 10) }

// Expected returns nil when r is zero or above, and otherwise an invalid_params refusal for expected_revision. A mutation request runs
// it before the store opens a transaction.
func (r Revision) Expected() error {
	if r >= 0 {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "expected_revision", "a revision is never below zero")
}

// Generation is the turn counter for one session. Every turn start moves it forward by one, admitted or not, in the transaction that
// starts the turn execution. A started admission and a worker execution carry the generation from their turn start, and the store
// refuses a late write from an earlier turn as stale_generation.
type Generation int64

// String returns g in decimal.
func (g Generation) String() string { return strconv.FormatInt(int64(g), 10) }

// Expected returns nil when g is zero or above, and otherwise an invalid_params refusal for expected_generation. A session that never
// started a turn is at generation 0, so a request can expect zero. A mutation request runs it before the store opens a transaction.
func (g Generation) Expected() error {
	if g >= 0 {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "expected_generation", "a generation is never below zero")
}

// Fence binds a started turn to the process running it: Epoch is the epoch for that process and Generation is the session generation
// from the turn start. A claim returns the fence, and every write for the turn presents the same fence until the turn settles.
type Fence struct {
	Epoch      Epoch
	Generation Generation
}
