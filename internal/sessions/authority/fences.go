package authority

import (
	"strconv"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// The counters below fence runtime ownership. Stores allocate values, callers pass them back verbatim, and stale values fail with *fault.Stale.

// Epoch identifies a single icebath process run on an open store file. Store epochs start at 1 and are never reused; fenced writes fail
// with stale_epoch after retirement or ownership transfer.
type Epoch int64

// String formats e in base 10.
func (e Epoch) String() string { return strconv.FormatInt(int64(e), 10) }

// Revision counts committed runtime changes to a session. Each receipted mutation or receipt advances it by 1; mutations fail with
// revision_conflict when the session has moved past the expected revision.
type Revision int64

// String formats r in base 10.
func (r Revision) String() string { return strconv.FormatInt(int64(r), 10) }

// Expected returns nil if r >= 0, or an invalid_params refusal for expected_revision.
func (r Revision) Expected() error {
	if r >= 0 {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "expected_revision", "revision cannot be negative")
}

// Generation counts turns started on a session. Each turn start advances it by 1; late writes from earlier turns fail with stale_generation.
type Generation int64

// String formats g in base 10.
func (g Generation) String() string { return strconv.FormatInt(int64(g), 10) }

// Expected returns nil if g >= 0, or an invalid_params refusal for expected_generation.
func (g Generation) Expected() error {
	if g >= 0 {
		return nil
	}
	return fault.Refuse(fault.ReasonInvalidParams, "expected_generation", "generation cannot be negative")
}

// Fence pairs an owner Epoch with a session Generation for a started turn. Claims return a Fence that writes present until settlement.
type Fence struct {
	Epoch      Epoch
	Generation Generation
}
