package sessions

import (
	"context"
	"errors"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// End reasons marking a hidden session as a spend ledger. A spend ledger records only background
// model spend when no full transcript is kept (such as curator merges or reviews after session deletion).
const (
	LedgerCurator = "curator_ledger"
	LedgerReview  = "review_origin_deleted"
)

// IsLedger reports whether endReason marks a spend ledger. Ledgers are exempt from conversation
// archiving and pruning because they are the sole record of background model cost.
func IsLedger(endReason string) bool {
	return endReason == LedgerCurator || endReason == LedgerReview
}

// Spend is one entry of spend to record on a session: the auxiliary task it counts under and the call.
type Spend struct {
	Task string
	Call AuxiliaryCall
}

// Ledger returns the daily spend ledger for profile on now's local date, creating a hidden ended session
// with the given source and end reason (LedgerCurator or LedgerReview) if needed. Because usage rows do not
// store individual timestamps and reports group sessions by start time, bucketing ledgers per day ensures
// date-range reports count exact daily spend.
func Ledger(ctx context.Context, store Store, profile, source, title, reason string, now time.Time) (string, error) {
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	listed, _, err := ListBare(ctx, store, &sessionsv1.Filter{Profile: profile, Source: source, EndReason: reason, Limit: 8,
		IncludeHidden: true, IncludeArchived: true, IncludeEmpty: true, StartedAfter: timestamppb.New(midnight.Add(-time.Nanosecond))})
	if err != nil {
		return "", err
	}
	for _, kept := range listed {
		// The reason is checked here as well, so a store that does not filter by it cannot hand back a transcript.
		if kept.GetId() != "" && kept.GetEndReason() == reason {
			return kept.GetId(), nil
		}
	}
	holder, err := store.Create(ctx, &sessionsv1.Session{Profile: profile, Source: source, Title: title, Hidden: true,
		Created: timestamppb.New(now)})
	if err != nil {
		return "", err
	}
	if err := store.End(ctx, holder.GetId(), reason); err != nil {
		return "", err
	}
	return holder.GetId(), nil
}

// Attribute records entries[from:] on the session returned by target in order and returns the total recorded count.
// target is called initially and retried once with retired=true if that session was deleted, allowing the caller
// to fall back to a spend ledger. Pass the returned count as from when retrying after a partial failure.
func Attribute(ctx context.Context, store Store, entries []Spend, from int, target func(retired bool) (string, error)) (int, error) {
	if from >= len(entries) {
		return len(entries), nil
	}
	id, err := target(false)
	if err != nil {
		return from, err
	}
	again := false
	for i := from; i < len(entries); i++ {
		err := store.AuxiliaryUsage(ctx, id, entries[i].Task, entries[i].Call)
		if _, retired := errors.AsType[*fault.Retired](err); (retired || errors.Is(err, ErrNotFound)) && !again {
			again = true
			if id, err = target(true); err != nil {
				return i, err
			}
			err = store.AuxiliaryUsage(ctx, id, entries[i].Task, entries[i].Call)
		}
		if err != nil {
			return i, err
		}
	}
	return len(entries), nil
}
