package sessions

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

type ledgerCharge struct {
	session string
	task    string
	input   int64
}

type fakeLedgerStore struct {
	Store
	next    int
	rows    []*sessionsv1.Session
	charges []ledgerCharge
	// ignoreReason simulates a store that does not filter Bare by EndReason.
	ignoreReason bool
	// failAt fails AuxiliaryUsage on the zero-based call index when non-nil.
	failAt map[int]error
	// failSession fails AuxiliaryUsage for the named session ID.
	failSession map[string]error
	calls       int
}

func (f *fakeLedgerStore) Bare(_ context.Context, filter *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	var out []*sessionsv1.Session
	for _, row := range f.rows {
		if filter.GetProfile() != "" && row.GetProfile() != filter.GetProfile() {
			continue
		}
		if filter.GetSource() != "" && row.GetSource() != filter.GetSource() {
			continue
		}
		if !f.ignoreReason && filter.GetEndReason() != "" && row.GetEndReason() != filter.GetEndReason() {
			continue
		}
		if after := filter.GetStartedAfter(); after != nil && row.GetCreated() != nil && !row.GetCreated().AsTime().After(after.AsTime()) {
			continue
		}
		out = append(out, proto.CloneOf(row))
	}
	return out, false, nil
}

func (f *fakeLedgerStore) Create(_ context.Context, session *sessionsv1.Session, _ ...*sessionsv1.Message) (*sessionsv1.Session, error) {
	f.next++
	copyRow := proto.CloneOf(session)
	copyRow.Id = fmt.Sprintf("ledger-%d", f.next)
	f.rows = append(f.rows, copyRow)
	return proto.CloneOf(copyRow), nil
}

func (f *fakeLedgerStore) End(_ context.Context, id, reason string) error {
	for _, row := range f.rows {
		if row.GetId() == id {
			row.EndReason = reason
			return nil
		}
	}
	return ErrNotFound
}

func (f *fakeLedgerStore) AuxiliaryUsage(_ context.Context, id, task string, call AuxiliaryCall) error {
	idx := f.calls
	f.calls++
	if err := f.failAt[idx]; err != nil {
		return err
	}
	if err := f.failSession[id]; err != nil {
		return err
	}
	f.charges = append(f.charges, ledgerCharge{session: id, task: task, input: call.Tokens.Input})
	return nil
}

func TestLedgerReusesOneHiddenEndedSessionPerDay(t *testing.T) {
	ctx := t.Context()
	loc := time.FixedZone("UTC-7", -7*3600)
	day1Morning := time.Date(2026, 6, 10, 8, 30, 0, 0, loc)
	day1Evening := time.Date(2026, 6, 10, 23, 15, 0, 0, loc)
	day2 := day1Morning.Add(24 * time.Hour)

	store := &fakeLedgerStore{ignoreReason: true}
	// Pre-seed a session of the same profile, source, and day that has no matching end reason.
	if _, err := store.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "curator", Hidden: true}); err != nil {
		t.Fatal(err)
	}
	unmatchedID := store.rows[0].GetId()

	first, err := Ledger(ctx, store, "default", "curator", "Curator spend", LedgerCurator, day1Morning)
	if err != nil {
		t.Fatal(err)
	}
	if first == unmatchedID {
		t.Fatalf("Ledger returned session %q without end_reason %q", first, LedgerCurator)
	}
	var made *sessionsv1.Session
	for _, row := range store.rows {
		if row.GetId() == first {
			made = row
		}
	}
	if made == nil || !made.GetHidden() || made.GetEndReason() != LedgerCurator || made.GetProfile() != "default" || made.GetSource() != "curator" {
		t.Fatalf("created ledger = %v, want hidden ended curator ledger", made)
	}

	// Second call on the same local day reuses the same ledger.
	sameDay, err := Ledger(ctx, store, "default", "curator", "Curator spend", LedgerCurator, day1Evening)
	if err != nil {
		t.Fatal(err)
	}
	if sameDay != first {
		t.Fatalf("second Ledger on same day returned %q, want %q", sameDay, first)
	}

	// A different reason or profile on the same day creates a separate ledger.
	otherReason, err := Ledger(ctx, store, "default", "curator", "Review spend", LedgerReview, day1Evening)
	if err != nil {
		t.Fatal(err)
	}
	if otherReason == first || otherReason == unmatchedID {
		t.Fatalf("Ledger with different reason returned %q, want fresh session", otherReason)
	}
	otherProfile, err := Ledger(ctx, store, "work", "curator", "Curator spend", LedgerCurator, day1Evening)
	if err != nil {
		t.Fatal(err)
	}
	if otherProfile == first || otherProfile == otherReason {
		t.Fatalf("Ledger for another profile returned %q, want fresh session", otherProfile)
	}

	// A call the next day creates a new ledger session.
	nextDay, err := Ledger(ctx, store, "default", "curator", "Curator spend", LedgerCurator, day2)
	if err != nil {
		t.Fatal(err)
	}
	if nextDay == first || nextDay == unmatchedID {
		t.Fatalf("Ledger on next day returned %q, want a new session", nextDay)
	}
}

func TestAttributeResumesAndFallsBackOnceOnRetiredTarget(t *testing.T) {
	ctx := t.Context()
	entries := []Spend{
		{Task: "curator", Call: AuxiliaryCall{Tokens: TokenCounts{Input: 10}}},
		{Task: "curator", Call: AuxiliaryCall{Tokens: TokenCounts{Input: 20}}},
		{Task: "curator", Call: AuxiliaryCall{Tokens: TokenCounts{Input: 30}}},
		{Task: "curator", Call: AuxiliaryCall{Tokens: TokenCounts{Input: 40}}},
		{Task: "curator", Call: AuxiliaryCall{Tokens: TokenCounts{Input: 50}}},
	}

	t.Run("resumes without double counting", func(t *testing.T) {
		boom := errors.New("temporary write failure")
		store := &fakeLedgerStore{failAt: map[int]error{2: boom}}
		done, err := Attribute(ctx, store, entries, 0, func(bool) (string, error) { return "s1", nil })
		if !errors.Is(err, boom) || done != 2 {
			t.Fatalf("first Attribute = (%d, %v), want (2, %v)", done, err, boom)
		}
		done, err = Attribute(ctx, store, entries, done, func(bool) (string, error) { return "s1", nil })
		if err != nil || done != len(entries) {
			t.Fatalf("retry Attribute = (%d, %v), want (%d, nil)", done, err, len(entries))
		}
		want := []ledgerCharge{
			{session: "s1", task: "curator", input: 10},
			{session: "s1", task: "curator", input: 20},
			{session: "s1", task: "curator", input: 30},
			{session: "s1", task: "curator", input: 40},
			{session: "s1", task: "curator", input: 50},
		}
		if !slices.Equal(store.charges, want) {
			t.Fatalf("recorded charges = %+v, want %+v", store.charges, want)
		}
	})

	for name, missingErr := range map[string]error{
		"retired":  &fault.Retired{Session: "gone"},
		"notFound": ErrNotFound,
	} {
		t.Run("falls back once on "+name, func(t *testing.T) {
			store := &fakeLedgerStore{failSession: map[string]error{"gone": missingErr}}
			var retiredCalls int
			done, err := Attribute(ctx, store, entries[:3], 0, func(retired bool) (string, error) {
				if retired {
					retiredCalls++
					return "ledger-day", nil
				}
				return "gone", nil
			})
			if err != nil || done != 3 || retiredCalls != 1 {
				t.Fatalf("Attribute = (%d, %v) with retiredCalls=%d, want (3, nil, 1)", done, err, retiredCalls)
			}
			want := []ledgerCharge{
				{session: "ledger-day", task: "curator", input: 10},
				{session: "ledger-day", task: "curator", input: 20},
				{session: "ledger-day", task: "curator", input: 30},
			}
			if !slices.Equal(store.charges, want) {
				t.Fatalf("charges = %+v, want %+v", store.charges, want)
			}

			// If the fallback target also fails as retired, target(true) is not called a second time.
			bothGone := &fakeLedgerStore{failSession: map[string]error{"gone": missingErr, "also-gone": missingErr}}
			retiredCalls = 0
			done, err = Attribute(ctx, bothGone, entries[:2], 0, func(retired bool) (string, error) {
				if retired {
					retiredCalls++
					return "also-gone", nil
				}
				return "gone", nil
			})
			if !errors.Is(err, missingErr) || done != 0 || retiredCalls != 1 {
				t.Fatalf("Attribute with gone fallback = (%d, %v) retiredCalls=%d, want (0, %v, 1)", done, err, retiredCalls, missingErr)
			}
		})
	}
}
