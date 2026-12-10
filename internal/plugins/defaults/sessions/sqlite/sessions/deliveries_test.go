package sessions

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// obligOf returns the obligation with the id: a reply worded after the id, owed to chat 42 of the chat app telegram under the session key
// sk-<id>, with no thread and no profile
func obligOf(id string) authority.Obligation {
	return authority.Obligation{ID: id, SessionKey: "sk-" + id, Platform: "telegram", Chat: "42", Content: "reply " + id}
}

// obligAs returns the obligation the way the store keeps it, with its profile as authority.ObligationProfile returns it
func obligAs(obligation authority.Obligation) authority.Obligation {
	obligation.Profile = authority.ObligationProfile(obligation.Profile)
	return obligation
}

// obligRecord records the obligation through the store and fails the test when the record fails
func obligRecord(t *testing.T, st *store, obligation authority.Obligation) {
	t.Helper()
	if err := (deliveries{st}).Record(t.Context(), obligation); err != nil {
		t.Fatalf("Record(%s): %v", obligation.ID, err)
	}
}

// obligFail marks the obligation failed with the error and fails the test when the mark fails
func obligFail(t *testing.T, st *store, id, failure string) {
	t.Helper()
	if err := (deliveries{st}).MarkFailed(t.Context(), id, failure); err != nil {
		t.Fatalf("MarkFailed(%s): %v", id, err)
	}
}

// obligAttempting marks the obligation attempting and fails the test when the mark fails
func obligAttempting(t *testing.T, st *store, id string) {
	t.Helper()
	if err := (deliveries{st}).MarkAttempting(t.Context(), id); err != nil {
		t.Fatalf("MarkAttempting(%s): %v", id, err)
	}
}

// obligOwned stores owner as the owner of the rows with the ids, NULL for an empty owner, the way a process that recorded or claimed them
// and then stopped leaves them
func obligOwned(t *testing.T, st *store, owner string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		fencedExec(t, st, `UPDATE delivery_obligations SET owner = NULLIF(?, '') WHERE obligation_id = ?`, owner, id)
	}
}

// obligStored returns the stored row of the obligation, nil when the table has none, and fails the test when the read fails
func obligStored(t *testing.T, st *store, id string) *obligRow {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	rows, err := queryOblig(t.Context(), db, `SELECT `+obligColumns+` FROM delivery_obligations WHERE obligation_id = ?`, id)
	if err != nil {
		t.Fatalf("the row of %s: %v", id, err)
	}
	if len(rows) == 0 {
		return nil
	}
	return &rows[0]
}

// obligIs fails the test unless the stored row of the obligation has the state, attempts, owner and error given
func obligIs(t *testing.T, st *store, id string, state authority.ObligationState, attempts int, owner, failure string) {
	t.Helper()
	row := obligStored(t, st, id)
	if row == nil || row.state != state || row.attempts != attempts || row.owner != owner || row.failure != failure {
		t.Fatalf("the row of %s reads %+v, want %s with %d attempts, owner %q and error %q", id, row, state, attempts, owner, failure)
	}
}

// obligCount returns how many rows the table has
func obligCount(t *testing.T, st *store) string {
	t.Helper()
	return fencedText(t, st, `SELECT COUNT(*) FROM delivery_obligations`)
}

// obligRecover runs the boot sweep of the store and fails the test when it fails
func obligRecover(t *testing.T, st *store, sweep sessions.DeliverySweep) []authority.ClaimedObligation {
	t.Helper()
	claimed, err := (deliveries{st}).Recover(t.Context(), sweep)
	if err != nil {
		t.Fatalf("Recover(%+v): %v", sweep, err)
	}
	return claimed
}

// obligRetry runs the runtime sweep of the store for the app connection and fails the test when it fails
func obligRetry(t *testing.T, st *store, platform, profile string, when time.Time, due ...authority.RetryDue) []authority.ClaimedObligation {
	t.Helper()
	claimed, err := (deliveries{st}).Retry(t.Context(), platform, profile, when, due)
	if err != nil {
		t.Fatalf("Retry(%s, %q): %v", platform, profile, err)
	}
	return claimed
}

// obligCandidates returns the retry candidates of the store for the app connection and fails the test when the read fails
func obligCandidates(t *testing.T, st *store, platform, profile string) []authority.RetryCandidate {
	t.Helper()
	candidates, err := (deliveries{st}).RetryCandidates(t.Context(), platform, profile)
	if err != nil {
		t.Fatalf("RetryCandidates(%s, %q): %v", platform, profile, err)
	}
	return candidates
}

// obligDue returns the retry item for the stored row of the obligation, with the updated time, error and attempts a candidate read would
// give, due at the time given
func obligDue(t *testing.T, st *store, id string, at time.Time) authority.RetryDue {
	t.Helper()
	row := obligStored(t, st, id)
	if row == nil {
		t.Fatalf("the table has no row %s", id)
	}
	return authority.RetryDue{RetryCandidate: authority.RetryCandidate{ID: id, Updated: fromSeconds(row.updated), LastError: row.failure,
		Attempts: row.attempts}, NotBefore: at}
}

// obligIDs returns the ids of the claims in their order
func obligIDs(claims []authority.ClaimedObligation) []string {
	out := []string{}
	for _, claim := range claims {
		out = append(out, claim.ID)
	}
	return out
}

// A reply is recorded before its send as a pending row of this process with no attempt spent and stamped now, its thread none when it is
// empty and its profile without the spaces at its ends, default when nothing is left. Recording the id again starts the row over, and
// the marks set the state and the error, cut to its first 500 characters, whoever owns the row, each moving the updated time also past a
// time the clock has not reached. Every refusal comes before the write (upstream test_record_starts_pending and the cut error of
// test_owners_and_failed_rows_are_read_by_exact_stamp)
func TestDeliveriesRecordAPendingRowBeforeTheSend(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, d, self := t.Context(), deliveries{st}, st.self()
	plain := obligOf("o-plain")
	obligRecord(t, st, plain)
	row := obligStored(t, st, "o-plain")
	if row == nil || row.obligation != obligAs(plain) || row.state != authority.ObligationPending || row.attempts != 0 || row.owner != self ||
		row.failure != "" || row.created != row.updated || !delegRecent(fromSeconds(row.created)) {
		t.Fatalf("the recorded row reads %+v", row)
	}
	kinds := fencedText(t, st, `SELECT typeof(thread_id) || ' ' || typeof(last_error) FROM delivery_obligations WHERE obligation_id = 'o-plain'`)
	if kinds != "null null" {
		t.Fatalf("an empty thread and no error are stored as %s, want none", kinds)
	}
	for id, profile := range map[string]string{"o-bot": " bot ", "o-spaces": "  ", "o-default": "default"} {
		threaded := obligOf(id)
		threaded.Thread, threaded.Profile = "7", profile
		obligRecord(t, st, threaded)
		row := obligStored(t, st, id)
		if row == nil || row.obligation.Thread != "7" || row.obligation.Profile != authority.ObligationProfile(profile) {
			t.Fatalf("the row recorded with profile %q reads %+v", profile, row)
		}
	}
	if profile := obligStored(t, st, "o-bot").obligation.Profile; profile != "bot" {
		t.Fatalf("the profile \" bot \" is stored as %q", profile)
	}
	if profile := obligStored(t, st, "o-spaces").obligation.Profile; profile != authority.ObligationDefaultProfile {
		t.Fatalf("a profile of spaces is stored as %q", profile)
	}

	obligFail(t, st, "o-plain", strings.Repeat("x", 600))
	obligIs(t, st, "o-plain", authority.ObligationFailed, 0, self, strings.Repeat("x", authority.ObligationErrorMax))
	ahead := now() + 3600
	fencedExec(t, st, `UPDATE delivery_obligations SET attempts = 2, owner = 'gone', updated_at = ? WHERE obligation_id = 'o-plain'`, ahead)
	obligRecord(t, st, plain)
	obligIs(t, st, "o-plain", authority.ObligationPending, 0, self, "")
	if again := obligStored(t, st, "o-plain"); !(again.updated > ahead) || !delegRecent(fromSeconds(again.created)) {
		t.Fatalf("recording the id again stamped %f and %f, want a creation now and an update past %f", again.created, again.updated, ahead)
	}

	obligOwned(t, st, "gone", "o-plain")
	before := obligStored(t, st, "o-plain").updated
	obligFail(t, st, "o-plain", "boom")
	obligIs(t, st, "o-plain", authority.ObligationFailed, 0, "gone", "boom")
	obligAttempting(t, st, "o-plain")
	obligIs(t, st, "o-plain", authority.ObligationAttempting, 0, "gone", "")
	if err := d.MarkDelivered(ctx, "o-plain"); err != nil {
		t.Fatal(err)
	}
	obligIs(t, st, "o-plain", authority.ObligationDelivered, 0, "gone", "")
	obligFail(t, st, "o-plain", "")
	obligIs(t, st, "o-plain", authority.ObligationFailed, 0, "gone", "")
	if kind := fencedText(t, st, `SELECT typeof(last_error) FROM delivery_obligations WHERE obligation_id = 'o-plain'`); kind != "null" {
		t.Fatalf("a failure with no error is stored as %s, want none", kind)
	}
	if after := obligStored(t, st, "o-plain").updated; !(after > before) {
		t.Fatalf("the marks left the updated time at %f, which the record had put at %f", after, before)
	}
	if err := d.MarkDelivered(ctx, "o-missing"); err != nil || obligStored(t, st, "o-missing") != nil {
		t.Fatalf("a mark of an id the table does not have answered %v and wrote a row", err)
	}

	count := obligCount(t, st)
	for field, obligation := range map[string]authority.Obligation{
		"obligation_id": {SessionKey: "sk", Platform: "telegram", Chat: "42", Content: "reply"},
		"session_key":   {ID: "o-refused", Platform: "telegram", Chat: "42", Content: "reply"},
		"platform":      {ID: "o-refused", SessionKey: "sk", Chat: "42", Content: "reply"},
		"chat_id":       {ID: "o-refused", SessionKey: "sk", Platform: "telegram", Content: "reply"},
	} {
		delegRefused(t, d.Record(ctx, obligation), field, "a record without "+field)
		delegRefused(t, d.RecordCrashLeft(ctx, obligation, time.Time{}), field, "a crash-left record without "+field)
	}
	wide := obligOf(strings.Repeat("o", authority.IdentityMax+1))
	delegRefused(t, d.Record(ctx, wide), "obligation_id", "a record with an id past the identity limit")
	delegRefused(t, d.MarkAttempting(ctx, ""), "obligation_id", "an attempting mark without an id")
	delegRefused(t, d.MarkDelivered(ctx, ""), "obligation_id", "a delivered mark without an id")
	delegRefused(t, d.MarkFailed(ctx, "", "boom"), "obligation_id", "a failed mark without an id")
	_, err := d.ReleaseRuntimeClaim(ctx, "", "")
	delegRefused(t, err, "obligation_id", "a release without an id")
	_, err = d.RetryCandidates(ctx, "", "")
	delegRefused(t, err, "platform", "a candidate read without a chat app")
	_, err = d.Retry(ctx, "", "", time.Time{}, []authority.RetryDue{{RetryCandidate: authority.RetryCandidate{ID: "o-plain"}}})
	delegRefused(t, err, "platform", "a runtime sweep without a chat app")
	if after := obligCount(t, st); after != count {
		t.Fatalf("the refused calls left %s rows, want %s", after, count)
	}
}

// A process without a key in the process list stamps no row: a record and the boot sweep are refused with sessions.ErrNoProcess after
// the checks of their input, and the verbs that read or settle the rows of this process answer nothing, all without touching the store
// (upstream test_missing_current_process_start_stamp_fails_closed and the unknown start times of
// test_owners_and_failed_rows_are_read_by_exact_stamp, test_release_runtime_claim_refunds_only_this_owners_attempting_row and
// test_runtime_sweep_claims_due_unchanged_rows_of_this_owner)
func TestDeliveriesProcessWithoutAKeyOwnsNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	keyless := deliveries{&store{registry: &sessions.Registry{}}}
	delegRefused(t, keyless.Record(ctx, authority.Obligation{}), "obligation_id", "a keyless record without an id")
	if err := keyless.Record(ctx, obligOf("o-keyless")); !errors.Is(err, sessions.ErrNoProcess) {
		t.Fatalf("a process without a key recorded a reply: %v", err)
	}
	if claimed, err := keyless.Recover(ctx, sessions.DeliverySweep{}); claimed != nil || !errors.Is(err, sessions.ErrNoProcess) {
		t.Fatalf("a process without a key swept %v, %v", obligIDs(claimed), err)
	}
	if released, err := keyless.ReleaseRuntimeClaim(ctx, "o-keyless", "gone"); released || err != nil {
		t.Fatalf("a process without a key released a claim: %v, %v", released, err)
	}
	if candidates, err := keyless.RetryCandidates(ctx, "telegram", ""); candidates != nil || err != nil {
		t.Fatalf("a process without a key read candidates %v, %v", candidates, err)
	}
	due := []authority.RetryDue{{RetryCandidate: authority.RetryCandidate{ID: "o-keyless"}}}
	if claimed, err := keyless.Retry(ctx, "telegram", "", time.Time{}, due); claimed != nil || err != nil {
		t.Fatalf("a process without a key retried %v, %v", obligIDs(claimed), err)
	}
	if failed, err := keyless.Failed(ctx); failed != nil || err != nil {
		t.Fatalf("a process without a key read failed rows %v, %v", failed, err)
	}
}

// The owners are those of the rows still owed, an empty string for a row no process owns, and a delivered row counts for none. The
// failed rows and the retry candidates are those of this process exactly, the candidates of one chat app and one profile compared without
// its spaces (upstream test_owners_and_failed_rows_are_read_by_exact_stamp)
func TestDeliveriesReadsKeepToTheExactOwner(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, _ := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	ctx := t.Context()
	obligRecord(t, first, obligOf("o-pending"))
	mine := obligOf("o-mine")
	mine.Profile = " bot "
	obligRecord(t, second, mine)
	obligFail(t, second, "o-mine", strings.Repeat("x", 600))
	obligRecord(t, first, obligOf("o-done"))
	if err := (deliveries{first}).MarkDelivered(ctx, "o-done"); err != nil {
		t.Fatal(err)
	}
	if err := (deliveries{first}).RecordCrashLeft(ctx, obligOf("o-left"), time.Time{}); err != nil {
		t.Fatal(err)
	}
	owners, err := (deliveries{first}).Owners(ctx)
	want := []string{"", first.self(), second.self()}
	slices.Sort(want)
	if err != nil || !slices.Equal(owners, want) {
		t.Fatalf("Owners = %q, %v, want %q", owners, err, want)
	}
	cut := strings.Repeat("x", authority.ObligationErrorMax)
	row := obligStored(t, second, "o-mine")
	failed, err := (deliveries{second}).Failed(ctx)
	wantFailed := authority.FailedObligation{Platform: "telegram", Profile: "bot", Updated: fromSeconds(row.updated), LastError: cut,
		Created: fromSeconds(row.created)}
	if err != nil || len(failed) != 1 || failed[0].Platform != wantFailed.Platform || failed[0].Profile != wantFailed.Profile ||
		!failed[0].Updated.Equal(wantFailed.Updated) || failed[0].LastError != cut || failed[0].Attempts != 0 ||
		!failed[0].Created.Equal(wantFailed.Created) {
		t.Fatalf("Failed of the second process = %+v, %v, want %+v", failed, err, wantFailed)
	}
	if none, err := (deliveries{first}).Failed(ctx); err != nil || len(none) != 0 {
		t.Fatalf("Failed of the first process = %+v, %v, want none", none, err)
	}
	for _, profile := range []string{"bot", " bot "} {
		candidates := obligCandidates(t, second, "telegram", profile)
		if len(candidates) != 1 || candidates[0].ID != "o-mine" || !candidates[0].Updated.Equal(fromSeconds(row.updated)) ||
			candidates[0].LastError != cut || candidates[0].Attempts != 0 {
			t.Fatalf("the candidates of profile %q = %+v", profile, candidates)
		}
	}
	for what, reader := range map[string]struct {
		st                *store
		platform, profile string
	}{
		"the default profile": {second, "telegram", ""},
		"another chat app":    {second, "slack", "bot"},
		"another process":     {first, "telegram", "bot"},
	} {
		if candidates := obligCandidates(t, reader.st, reader.platform, reader.profile); len(candidates) != 0 {
			t.Fatalf("the candidates of %s = %+v, want none", what, candidates)
		}
	}
}

// A reply a stopped process saved but never recorded goes in attempting and unowned, unless a row with the same session key and content
// was recorded at or after the time given, a zero time counting every such row, and a second call with its id writes nothing. The boot
// sweep then sends each such row once, with a marker, and leaves the rows of live processes alone (upstream
// test_crash_left_reply_is_unowned_attempting_and_idempotent)
func TestDeliveriesCrashLeftReplyIsUnownedAttemptingAndRecordedOnce(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, d, self := t.Context(), deliveries{st}, st.self()
	ledgered := obligOf("o-ledgered")
	ledgered.Content = "hello"
	obligRecord(t, st, ledgered)
	since := time.Now().Add(-time.Second)
	again := authority.Obligation{ID: "o-crash-1", SessionKey: "sk-o-ledgered", Platform: "telegram", Chat: "42", Content: "hello"}
	if err := d.RecordCrashLeft(ctx, again, since); err != nil || obligStored(t, st, "o-crash-1") != nil {
		t.Fatalf("a crash-left reply recorded since the time given went in again: %v", err)
	}
	fresh := authority.Obligation{ID: "o-crash-2", SessionKey: "sk-new", Platform: "telegram", Chat: "42", Thread: "7", Content: "hello"}
	if err := d.RecordCrashLeft(ctx, fresh, since); err != nil {
		t.Fatal(err)
	}
	obligIs(t, st, "o-crash-2", authority.ObligationAttempting, 0, "", "")
	if kind := fencedText(t, st, `SELECT typeof(owner) FROM delivery_obligations WHERE obligation_id = 'o-crash-2'`); kind != "null" {
		t.Fatalf("a crash-left reply stores its owner as %s, want none", kind)
	}
	if row := obligStored(t, st, "o-crash-2"); row.obligation != obligAs(fresh) || !delegRecent(fromSeconds(row.created)) {
		t.Fatalf("the crash-left row reads %+v", row)
	}
	other := fresh
	other.Content = "other"
	if err := d.RecordCrashLeft(ctx, other, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if content := obligStored(t, st, "o-crash-2").obligation.Content; content != "hello" {
		t.Fatalf("a second crash-left record of the id changed the reply to %q", content)
	}
	zero := again
	zero.ID = "o-crash-zero"
	if err := d.RecordCrashLeft(ctx, zero, time.Time{}); err != nil || obligStored(t, st, "o-crash-zero") != nil {
		t.Fatalf("a crash-left record with a zero time went in beside an earlier row of its reply: %v", err)
	}
	if err := d.RecordCrashLeft(ctx, again, time.Now().Add(time.Hour)); err != nil || obligStored(t, st, "o-crash-1") == nil {
		t.Fatalf("a crash-left reply recorded before the time given stayed out: %v", err)
	}
	owners, err := d.Owners(ctx)
	want := []string{"", self}
	slices.Sort(want)
	if err != nil || !slices.Equal(owners, want) {
		t.Fatalf("Owners = %q, %v, want %q", owners, err, want)
	}
	claimed := obligRecover(t, st, sessions.DeliverySweep{})
	if !slices.Equal(obligIDs(claimed), []string{"o-crash-2", "o-crash-1"}) {
		t.Fatalf("the boot sweep took %v, want the two crash-left rows in their order", obligIDs(claimed))
	}
	for _, claim := range claimed {
		if !claim.NeedsMarker || claim.Marker != "" || claim.Attempts != 1 || claim.Content != "hello" || claim.Runtime || claim.Adopted {
			t.Fatalf("the crash-left claim reads %+v", claim)
		}
		obligIs(t, st, claim.ID, authority.ObligationAttempting, 1, self, "")
	}
	if claimed[0].Thread != "7" {
		t.Fatalf("the crash-left claim lost its thread: %+v", claimed[0])
	}
	obligIs(t, st, "o-ledgered", authority.ObligationPending, 0, self, "")
}

// A claim of the runtime sweep whose send never started goes back to failed with its error and the attempt refunded, never below zero,
// only from attempting and only for the process that holds it (upstream test_release_runtime_claim_refunds_only_this_owners_attempting_row
// and test_boot_claim_whose_adapter_vanishes_is_left_for_the_reconnect_sweep)
func TestDeliveriesReleaseRuntimeClaimRefundsOnlyThisProcessAttemptingRow(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	me, _ := openTestStore(t, dir)
	old, _ := openTestStore(t, dir)
	ctx, mine := t.Context(), deliveries{me}
	obligRecord(t, me, obligOf("o-run"))
	obligAttempting(t, me, "o-run")
	fencedExec(t, me, `UPDATE delivery_obligations SET attempts = 1 WHERE obligation_id = 'o-run'`)
	if released, err := (deliveries{old}).ReleaseRuntimeClaim(ctx, "o-run", "adapter gone"); err != nil || released {
		t.Fatalf("another process released the claim: %v, %v", released, err)
	}
	obligIs(t, me, "o-run", authority.ObligationAttempting, 1, me.self(), "")
	if released, err := mine.ReleaseRuntimeClaim(ctx, "o-run", "adapter gone"); err != nil || !released {
		t.Fatalf("the holder could not release its claim: %v, %v", released, err)
	}
	obligIs(t, me, "o-run", authority.ObligationFailed, 0, me.self(), "adapter gone")
	failed, err := mine.Failed(ctx)
	if err != nil || len(failed) != 1 || failed[0].LastError != "adapter gone" || failed[0].Attempts != 0 {
		t.Fatalf("Failed after the release = %+v, %v", failed, err)
	}
	if released, err := mine.ReleaseRuntimeClaim(ctx, "o-run", ""); err != nil || released {
		t.Fatalf("a failed row was released again: %v, %v", released, err)
	}
	obligAttempting(t, me, "o-run")
	if released, err := mine.ReleaseRuntimeClaim(ctx, "o-run", ""); err != nil || !released {
		t.Fatalf("a claim with no attempt spent could not be released: %v, %v", released, err)
	}
	obligIs(t, me, "o-run", authority.ObligationFailed, 0, me.self(), "")
	if released, err := mine.ReleaseRuntimeClaim(ctx, "o-missing", "adapter gone"); err != nil || released {
		t.Fatalf("a release of an id the table does not have answered %v, %v", released, err)
	}
}

// The boot sweep takes up the owed rows of gone owners, the oldest recorded first, and leaves the rows of live owners and of its own
// process alone, also when the caller lists its own key among the gone. A pending row that never spent an attempt is claimed plainly and
// any other with a marker, and each claim makes the row attempting with one more attempt under the sweeper. The sweep reads its rows
// inside its write, so a row that a live process recorded again after the owners were read stays with that process, and a second sweep
// finds the claimed rows owned by a live process. The runtime sweep of the sweeper leaves its claims alone while they are sent, and a
// sweeper that stopped during its sends leaves them to the next boot, which sends each with a marker (upstream
// test_recoverable_sweep_claims_dead_owners_rows, test_dead_owner_pending_claimed_without_marker, test_live_owner_rows_never_claimed,
// test_recoverable_sweep_takes_owners_as_data_and_skips_rows_changed_since_the_read,
// test_boot_killed_inside_plain_redelivery_never_double_delivers and test_boot_claimed_row_is_not_reclaimed_by_runtime_sweep_mid_send)
func TestDeliveriesBootSweepClaimsTheRowsOfGoneOwners(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sweeper, _ := openTestStore(t, dir)
	live, _ := openTestStore(t, dir)
	gone := endedKey(t, dir)
	ctx := t.Context()
	for _, id := range []string{"o-plain", "o-failed", "o-attempting", "o-again", "o-live", "o-self"} {
		obligRecord(t, sweeper, obligOf(id))
	}
	obligFail(t, sweeper, "o-failed", "boom")
	obligAttempting(t, sweeper, "o-attempting")
	obligOwned(t, sweeper, gone, "o-plain", "o-failed", "o-attempting", "o-again")
	obligOwned(t, sweeper, live.self(), "o-live")
	owners, err := (deliveries{sweeper}).Owners(ctx)
	want := []string{gone, live.self(), sweeper.self()}
	slices.Sort(want)
	if err != nil || !slices.Equal(owners, want) {
		t.Fatalf("Owners = %q, %v, want %q", owners, err, want)
	}
	obligRecord(t, live, obligOf("o-again"))
	claimed := obligRecover(t, sweeper, sessions.DeliverySweep{Dead: []string{gone, sweeper.self()}})
	if !slices.Equal(obligIDs(claimed), []string{"o-plain", "o-failed", "o-attempting"}) {
		t.Fatalf("the boot sweep took %v", obligIDs(claimed))
	}
	if plain := (authority.ClaimedObligation{Obligation: obligAs(obligOf("o-plain")), Attempts: 1}); claimed[0] != plain {
		t.Fatalf("the plain claim reads %+v, want %+v", claimed[0], plain)
	}
	for i, failure := range []string{"boom", ""} {
		if c := claimed[i+1]; !c.NeedsMarker || c.Marker != "" || c.Attempts != 1 || c.LastError != failure || c.Runtime || c.Adopted {
			t.Fatalf("the claim of %s reads %+v", c.ID, c)
		}
	}
	obligIs(t, sweeper, "o-plain", authority.ObligationAttempting, 1, sweeper.self(), "")
	obligIs(t, sweeper, "o-failed", authority.ObligationAttempting, 1, sweeper.self(), "boom")
	obligIs(t, sweeper, "o-attempting", authority.ObligationAttempting, 1, sweeper.self(), "")
	obligIs(t, sweeper, "o-again", authority.ObligationPending, 0, live.self(), "")
	obligIs(t, sweeper, "o-live", authority.ObligationPending, 0, live.self(), "")
	obligIs(t, sweeper, "o-self", authority.ObligationPending, 0, sweeper.self(), "")
	if row := obligStored(t, sweeper, "o-plain"); !delegRecent(fromSeconds(row.updated)) {
		t.Fatalf("the claim did not stamp the row: %+v", row)
	}
	owners, err = (deliveries{sweeper}).Owners(ctx)
	want = []string{live.self(), sweeper.self()}
	slices.Sort(want)
	if err != nil || !slices.Equal(owners, want) {
		t.Fatalf("Owners after the sweep = %q, %v, want %q", owners, err, want)
	}
	if again := obligRecover(t, live, sessions.DeliverySweep{Dead: []string{gone}}); len(again) != 0 {
		t.Fatalf("a second sweep took the claimed rows %v", obligIDs(again))
	}
	if candidates := obligCandidates(t, sweeper, "telegram", ""); len(candidates) != 0 {
		t.Fatalf("the boot claims are runtime candidates %+v", candidates)
	}
	if retried := obligRetry(t, sweeper, "telegram", "", time.Time{}, obligDue(t, sweeper, "o-failed", time.Time{})); len(retried) != 0 {
		t.Fatalf("the runtime sweep took a boot claim while it was sent: %v", obligIDs(retried))
	}
	third, _ := openTestStore(t, dir)
	retaken := obligRecover(t, third, sessions.DeliverySweep{Dead: []string{sweeper.self()}})
	if !slices.Equal(obligIDs(retaken), []string{"o-plain", "o-failed", "o-attempting", "o-self"}) {
		t.Fatalf("the next boot took %v", obligIDs(retaken))
	}
	if c := retaken[0]; !c.NeedsMarker || c.Marker != "" || c.Attempts != 2 {
		t.Fatalf("a plain claim whose sender stopped is taken again as %+v, want a marker and a second attempt", c)
	}
	if c := retaken[3]; c.NeedsMarker || c.Attempts != 1 {
		t.Fatalf("a pending row that was never sent is taken as %+v, want no marker and one attempt", c)
	}
	obligIs(t, third, "o-plain", authority.ObligationAttempting, 2, third.self(), "")
}

// A row of a gone owner that spent its sends, or that was recorded more than a day before the sweep, is abandoned before the filters run,
// and a row of a chat app or app connection the sweep does not reach stays as it was with its attempts unspent, through more boots than
// its attempts allow, until a sweep reaches it. A nil list reaches everything, an empty one nothing, and a profile compares without its
// spaces (upstream test_recoverable_sweep_abandons_exhausted_and_filters_targets, test_absent_platform_does_not_burn_attempts and
// test_row_still_delivers_once_its_platform_returns)
func TestDeliveriesBootSweepAbandonsStaleRowsAndKeepsToItsConnections(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	gone := endedKey(t, dir)
	self := st.self()
	if sweep := (sessions.DeliverySweep{Dead: []string{gone}}); !sweep.Gone("") || !sweep.Gone(gone) || sweep.Gone(self) ||
		!sweep.Reaches("any", "any") {
		t.Fatalf("the sweep %+v judges owners or connections wrongly", sweep)
	}
	slack, bot := obligOf("o-slack"), obligOf("o-bot")
	slack.Platform, bot.Profile = "slack", "bot"
	obligRecord(t, st, obligOf("o-stale"))
	obligRecord(t, st, slack)
	obligRecord(t, st, bot)
	fencedExec(t, st, `UPDATE delivery_obligations SET created_at = created_at - ? WHERE obligation_id = 'o-stale'`,
		authority.ObligationStaleAfter.Seconds()+1)
	obligOwned(t, st, gone, "o-stale", "o-slack", "o-bot")
	untouched := map[string]float64{"o-slack": obligStored(t, st, "o-slack").updated, "o-bot": obligStored(t, st, "o-bot").updated}
	for _, sweep := range []sessions.DeliverySweep{
		{Dead: []string{gone}, Platforms: []string{"telegram"}, Targets: []sessions.DeliveryTarget{{Platform: "telegram", Profile: " "}}},
		{Dead: []string{gone}, Platforms: []string{}},
		{Dead: []string{gone}, Targets: []sessions.DeliveryTarget{}},
		{Dead: []string{gone}, Targets: []sessions.DeliveryTarget{{Platform: "slack", Profile: "bot"},
			{Platform: "telegram", Profile: "other"}}},
	} {
		if claimed := obligRecover(t, st, sweep); len(claimed) != 0 {
			t.Fatalf("the sweep %+v took %v", sweep, obligIDs(claimed))
		}
	}
	obligIs(t, st, "o-stale", authority.ObligationAbandoned, 0, gone, "")
	for id, updated := range untouched {
		obligIs(t, st, id, authority.ObligationPending, 0, gone, "")
		if row := obligStored(t, st, id); row.updated != updated {
			t.Fatalf("a sweep that does not reach %s stamped it", id)
		}
	}
	if owners, err := (deliveries{st}).Owners(t.Context()); err != nil || !slices.Equal(owners, []string{gone}) {
		t.Fatalf("Owners = %q, %v, want the gone owner of the rows left alone", owners, err)
	}
	claimed := obligRecover(t, st, sessions.DeliverySweep{Dead: []string{gone},
		Targets: []sessions.DeliveryTarget{{Platform: "slack", Profile: ""}, {Platform: "telegram", Profile: " bot "}}})
	if !slices.Equal(obligIDs(claimed), []string{"o-slack", "o-bot"}) || claimed[0].Platform != "slack" || claimed[1].Profile != "bot" {
		t.Fatalf("the sweep that reaches both connections took %+v", claimed)
	}

	obligRecord(t, st, obligOf("o-away"))
	obligAttempting(t, st, "o-away")
	for range authority.ObligationMaxAttempts + 2 {
		obligOwned(t, st, gone, "o-away")
		if away := obligRecover(t, st, sessions.DeliverySweep{Dead: []string{gone}, Platforms: []string{"discord"}}); len(away) != 0 {
			t.Fatalf("a sweep without the chat app of the row took %v", obligIDs(away))
		}
	}
	obligIs(t, st, "o-away", authority.ObligationAttempting, 0, gone, "")
	back := obligRecover(t, st, sessions.DeliverySweep{Dead: []string{gone}, Platforms: []string{"telegram"}})
	if !slices.Equal(obligIDs(back), []string{"o-away"}) || back[0].Attempts != 1 || !back[0].NeedsMarker {
		t.Fatalf("the sweep once the chat app is back took %+v", back)
	}

	obligRecord(t, st, obligOf("o-late"))
	obligOwned(t, st, gone, "o-late")
	later := time.Now().Add(authority.ObligationStaleAfter + time.Minute)
	if late := obligRecover(t, st, sessions.DeliverySweep{Now: later, Dead: []string{gone}}); len(late) != 0 {
		t.Fatalf("a sweep a day after the record took %v", obligIDs(late))
	}
	obligIs(t, st, "o-late", authority.ObligationAbandoned, 0, gone, "")
}

// A row of a gone owner is claimed once for each of its attempts, each claimer stopping before its send ended, and the sweep after the
// last attempt abandons it, so no reply is sent more than authority.ObligationMaxAttempts times and nothing is owed afterwards (upstream
// test_recoverable_sweep_abandons_spent_budgets)
func TestDeliveriesBootSweepAbandonsARowThatSpentItsSends(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	gone := endedKey(t, dir)
	obligRecord(t, st, obligOf("o-spent"))
	obligOwned(t, st, gone, "o-spent")
	for attempt := 1; attempt <= authority.ObligationMaxAttempts; attempt++ {
		obligFail(t, st, "o-spent", "boom")
		claimed := obligRecover(t, st, sessions.DeliverySweep{Dead: []string{gone}})
		if !slices.Equal(obligIDs(claimed), []string{"o-spent"}) || claimed[0].Attempts != attempt {
			t.Fatalf("the sweep of attempt %d took %+v", attempt, claimed)
		}
		obligOwned(t, st, gone, "o-spent")
	}
	obligFail(t, st, "o-spent", "boom")
	if claimed := obligRecover(t, st, sessions.DeliverySweep{Dead: []string{gone}}); len(claimed) != 0 {
		t.Fatalf("a row that spent its sends was taken again: %+v", claimed)
	}
	obligIs(t, st, "o-spent", authority.ObligationAbandoned, authority.ObligationMaxAttempts, gone, "boom")
	if owners, err := (deliveries{st}).Owners(t.Context()); err != nil || len(owners) != 0 {
		t.Fatalf("Owners after the abandonment = %q, %v, want none", owners, err)
	}
}

// A failed row of a gone owner that the rate limit of its chat app refused, in either form of the refusal, is adopted while the wait runs:
// the sweeper owns it from then on, it spends no attempt and keeps its state, error and updated time, and it comes back with the end of
// the wait and no marker. Once the wait is over the next sweep claims it with the flood marker and clears its error (upstream
// test_recoverable_sweep_adopts_a_flood_row_inside_its_wait and test_flood_policy_helpers)
func TestDeliveriesBootSweepAdoptsAFloodRowWhileItsWaitRuns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, _ := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	gone := endedKey(t, dir)
	obligRecord(t, first, obligOf("o-flood"))
	obligRecord(t, first, obligOf("o-wording"))
	obligFail(t, first, "o-flood", "flood_control:30")
	obligFail(t, first, "o-wording", "Flood control exceeded. Retry in 7 seconds")
	obligOwned(t, first, gone, "o-flood", "o-wording")
	rows := []*obligRow{obligStored(t, first, "o-flood"), obligStored(t, first, "o-wording")}
	at := fromSeconds(max(rows[0].updated, rows[1].updated)).Add(time.Second)
	adopted := obligRecover(t, first, sessions.DeliverySweep{Now: at, Dead: []string{gone}})
	if !slices.Equal(obligIDs(adopted), []string{"o-flood", "o-wording"}) {
		t.Fatalf("the sweep inside the waits took %v", obligIDs(adopted))
	}
	for i, wait := range []time.Duration{30 * time.Second, 7 * time.Second} {
		row, c := rows[i], adopted[i]
		if !c.Adopted || !c.NotBefore.Equal(fromSeconds(row.updated).Add(wait)) || c.Attempts != 0 || c.NeedsMarker || c.Marker != "" ||
			c.Runtime || c.LastError != row.failure {
			t.Fatalf("the adoption of %s reads %+v, want the end of a wait of %s", c.ID, c, wait)
		}
		obligIs(t, first, c.ID, authority.ObligationFailed, 0, first.self(), row.failure)
		if stored := obligStored(t, first, c.ID); stored.updated != row.updated {
			t.Fatalf("the adoption of %s stamped it", c.ID)
		}
	}
	failed, err := (deliveries{first}).Failed(t.Context())
	if err != nil || len(failed) != 2 || failed[0].LastError != "flood_control:30" || failed[1].Attempts != 0 {
		t.Fatalf("Failed of the adopter = %+v, %v", failed, err)
	}
	claimed := obligRecover(t, second, sessions.DeliverySweep{Now: fromSeconds(rows[0].updated).Add(31 * time.Second),
		Dead: []string{first.self()}})
	if !slices.Equal(obligIDs(claimed), []string{"o-flood", "o-wording"}) {
		t.Fatalf("the sweep after the waits took %v", obligIDs(claimed))
	}
	for i, c := range claimed {
		if c.Adopted || !c.NeedsMarker || c.Marker != authority.ObligationFloodMarker || c.Attempts != 1 || !c.NotBefore.IsZero() ||
			c.LastError != rows[i].failure {
			t.Fatalf("the claim of %s after its wait reads %+v", c.ID, c)
		}
		obligIs(t, second, c.ID, authority.ObligationAttempting, 1, second.self(), "")
	}
}

// The runtime sweep takes up the due items in their order, each only while its row is still failed under this process with the updated
// time, error and attempts of its candidate: a row failed again since the read stays, a row whose time has not come stays until it has,
// and an item given twice claims once. Each claim carries the reconnect marker, or the flood marker for a flood error, with the error it
// had and one more attempt, and a claim whose send never started goes back to failed and is a candidate again (upstream
// test_runtime_sweep_claims_due_unchanged_rows_of_this_owner, test_runtime_sweep_takes_deadlines_as_data_and_skips_rows_changed_since_the_read,
// test_claims_current_process_send_path_degraded_row, test_other_rejection_is_claimed_only_after_its_backoff and
// test_reconnect_only_row_is_never_timer_driven)
func TestDeliveriesRuntimeSweepClaimsDueRowsUnchangedSinceTheRead(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, d, self := t.Context(), deliveries{st}, st.self()
	failures := [][2]string{{"o-due", "send_path_degraded"}, {"o-later", "boom"}, {"o-flood", "flood_control:5"}, {"o-moved", "boom"}}
	for _, pair := range failures {
		obligRecord(t, st, obligOf(pair[0]))
		obligFail(t, st, pair[0], pair[1])
	}
	candidates := obligCandidates(t, st, "telegram", "")
	if len(candidates) != len(failures) {
		t.Fatalf("the candidates read %+v", candidates)
	}
	start := time.Now()
	var due []authority.RetryDue
	for i, candidate := range candidates {
		if candidate.ID != failures[i][0] || candidate.LastError != failures[i][1] || candidate.Attempts != 0 ||
			!candidate.Updated.Equal(fromSeconds(obligStored(t, st, candidate.ID).updated)) {
			t.Fatalf("candidate %d reads %+v", i, candidate)
		}
		notBefore := start
		if candidate.ID == "o-later" {
			notBefore = start.Add(time.Minute)
		}
		due = append(due, authority.RetryDue{RetryCandidate: candidate, NotBefore: notBefore})
	}
	obligFail(t, st, "o-moved", "boom")
	claimed := obligRetry(t, st, "telegram", "", start.Add(time.Second), due...)
	if !slices.Equal(obligIDs(claimed), []string{"o-due", "o-flood"}) {
		t.Fatalf("the runtime sweep took %v", obligIDs(claimed))
	}
	if c := claimed[0]; c.Obligation != obligAs(obligOf("o-due")) || !c.NeedsMarker || c.Marker != authority.ObligationReconnectedMarker ||
		!c.Runtime || c.LastError != "send_path_degraded" || c.Attempts != 1 || c.Adopted {
		t.Fatalf("the claim of o-due reads %+v", c)
	}
	if c := claimed[1]; c.Marker != authority.ObligationFloodMarker || c.LastError != "flood_control:5" || !c.Runtime || c.Attempts != 1 {
		t.Fatalf("the claim of o-flood reads %+v", c)
	}
	obligIs(t, st, "o-due", authority.ObligationAttempting, 1, self, "")
	obligIs(t, st, "o-flood", authority.ObligationAttempting, 1, self, "")
	obligIs(t, st, "o-later", authority.ObligationFailed, 0, self, "boom")
	obligIs(t, st, "o-moved", authority.ObligationFailed, 0, self, "boom")
	failed, err := d.Failed(ctx)
	if err != nil || len(failed) != 2 || failed[0].LastError != "boom" || failed[1].LastError != "boom" {
		t.Fatalf("Failed after the runtime sweep = %+v, %v", failed, err)
	}
	if again := obligRetry(t, st, "telegram", "", start.Add(time.Second), due...); len(again) != 0 {
		t.Fatalf("the same items took %v again", obligIDs(again))
	}
	later := obligRetry(t, st, "telegram", "", due[1].NotBefore, due[1], due[1])
	if !slices.Equal(obligIDs(later), []string{"o-later"}) || later[0].Marker != authority.ObligationReconnectedMarker ||
		later[0].Attempts != 1 {
		t.Fatalf("the sweep at the time of o-later took %+v", later)
	}
	if released, err := d.ReleaseRuntimeClaim(ctx, "o-due", "send_path_degraded"); err != nil || !released {
		t.Fatalf("the claim of o-due was not released: %v, %v", released, err)
	}
	obligIs(t, st, "o-due", authority.ObligationFailed, 0, self, "send_path_degraded")
	back := obligCandidates(t, st, "telegram", "")
	if len(back) != 2 || back[0].ID != "o-due" || back[0].LastError != "send_path_degraded" || back[0].Attempts != 0 || back[1].ID != "o-moved" {
		t.Fatalf("the candidates after the release read %+v", back)
	}
	retaken := obligRetry(t, st, "telegram", "", time.Time{}, authority.RetryDue{RetryCandidate: back[0]})
	if !slices.Equal(obligIDs(retaken), []string{"o-due"}) || retaken[0].Attempts != 1 {
		t.Fatalf("the released row was taken again as %+v", retaken)
	}
	if none := obligRetry(t, st, "telegram", "", time.Time{}); len(none) != 0 {
		t.Fatalf("a runtime sweep with no items took %v", obligIDs(none))
	}
}

// The runtime sweep takes up only the rows of this process on the chat app and profile it runs for: a row of another live process, of a
// process with the same pid, or of no process stays as it is even past its attempts, a row of another profile or chat app waits for its
// own connection, a delivered row is never taken again whatever error it keeps, and a row of this process that spent its sends or grew
// stale is abandoned, before its time comes (upstream test_other_live_owner_is_not_claimed_or_abandoned, test_unowned_row_is_not_claimed,
// test_same_pid_with_different_start_stamp_is_not_claimed, test_profile_scope_never_claims_another_bot_identity,
// test_claim_is_platform_scoped_and_not_reclaimed_while_attempting, test_current_owner_row_at_attempt_cap_is_abandoned,
// test_current_owner_stale_row_is_abandoned and test_delivered_row_is_never_reclaimed_by_reconnect_sweep)
func TestDeliveriesRuntimeSweepKeepsToThisProcessAndConnection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	other, _ := openTestStore(t, dir)
	ctx, self := t.Context(), st.self()
	reused := strconv.Itoa(keyPID(self)) + "-1-00000000-0-" + strings.Repeat("0", 16)
	reviewer, slack := obligOf("o-reviewer"), obligOf("o-slack")
	reviewer.Profile, slack.Platform = "reviewer", "slack"
	obligRecord(t, other, obligOf("o-theirs"))
	for _, obligation := range []authority.Obligation{obligOf("o-unowned"), obligOf("o-reused"), reviewer, slack, obligOf("o-cap"),
		obligOf("o-old"), obligOf("o-sent")} {
		obligRecord(t, st, obligation)
	}
	for _, id := range []string{"o-theirs", "o-unowned", "o-reused", "o-reviewer", "o-slack", "o-cap", "o-old", "o-sent"} {
		obligFail(t, st, id, "send_path_degraded")
	}
	fencedExec(t, st, `UPDATE delivery_obligations SET attempts = ? WHERE obligation_id IN ('o-theirs', 'o-cap')`,
		authority.ObligationMaxAttempts)
	fencedExec(t, st, `UPDATE delivery_obligations SET created_at = created_at - ? WHERE obligation_id = 'o-old'`,
		authority.ObligationStaleAfter.Seconds()+1)
	obligOwned(t, st, "", "o-unowned")
	obligOwned(t, st, reused, "o-reused")
	candidates := obligCandidates(t, st, "telegram", "")
	ids := []string{}
	for _, candidate := range candidates {
		ids = append(ids, candidate.ID)
	}
	// o-old was recorded more than a day before the others, so the candidates, the oldest recorded first, start with it
	if !slices.Equal(ids, []string{"o-old", "o-cap", "o-sent"}) {
		t.Fatalf("the candidates of this process are %v, want o-old, o-cap and o-sent, the oldest recorded first", ids)
	}
	var foreign []authority.RetryDue
	for _, id := range []string{"o-theirs", "o-unowned", "o-reused", "o-reviewer", "o-slack"} {
		foreign = append(foreign, obligDue(t, st, id, time.Time{}))
	}
	if taken := obligRetry(t, st, "telegram", "", time.Time{}, foreign...); len(taken) != 0 {
		t.Fatalf("the runtime sweep took the rows of others %v", obligIDs(taken))
	}
	obligIs(t, st, "o-theirs", authority.ObligationFailed, authority.ObligationMaxAttempts, other.self(), "send_path_degraded")
	obligIs(t, st, "o-unowned", authority.ObligationFailed, 0, "", "send_path_degraded")
	obligIs(t, st, "o-reused", authority.ObligationFailed, 0, reused, "send_path_degraded")
	obligIs(t, st, "o-reviewer", authority.ObligationFailed, 0, self, "send_path_degraded")
	obligIs(t, st, "o-slack", authority.ObligationFailed, 0, self, "send_path_degraded")
	far := time.Now().Add(time.Hour)
	if spent := obligRetry(t, st, "telegram", "", time.Time{}, obligDue(t, st, "o-cap", far), obligDue(t, st, "o-old", far)); len(spent) != 0 {
		t.Fatalf("the runtime sweep took spent rows %v", obligIDs(spent))
	}
	obligIs(t, st, "o-cap", authority.ObligationAbandoned, authority.ObligationMaxAttempts, self, "send_path_degraded")
	obligIs(t, st, "o-old", authority.ObligationAbandoned, 0, self, "send_path_degraded")
	scoped := obligRetry(t, st, "telegram", " reviewer ", time.Time{}, obligDue(t, st, "o-reviewer", time.Time{}))
	if !slices.Equal(obligIDs(scoped), []string{"o-reviewer"}) || scoped[0].Profile != "reviewer" {
		t.Fatalf("the sweep of the reviewer connection took %+v", scoped)
	}
	onSlack := obligRetry(t, st, "slack", "", time.Time{}, obligDue(t, st, "o-slack", time.Time{}))
	if !slices.Equal(obligIDs(onSlack), []string{"o-slack"}) {
		t.Fatalf("the sweep of the slack connection took %v", obligIDs(onSlack))
	}
	if again := obligRetry(t, st, "slack", "", time.Time{}, obligDue(t, st, "o-slack", time.Time{})); len(again) != 0 {
		t.Fatalf("a row whose send runs was taken again: %v", obligIDs(again))
	}
	if sent := obligRetry(t, st, "telegram", "", time.Time{}, obligDue(t, st, "o-sent", time.Time{})); len(sent) != 1 {
		t.Fatalf("the sweep of o-sent took %v", obligIDs(sent))
	}
	if err := (deliveries{st}).MarkDelivered(ctx, "o-sent"); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE delivery_obligations SET last_error = 'send_path_degraded' WHERE obligation_id = 'o-sent'`)
	if again := obligRetry(t, st, "telegram", "", time.Time{}, obligDue(t, st, "o-sent", time.Time{})); len(again) != 0 {
		t.Fatalf("a delivered row was taken again: %v", obligIDs(again))
	}
	obligIs(t, st, "o-sent", authority.ObligationDelivered, 1, self, "send_path_degraded")
}

// The record of a reply prunes in its write: a delivered or abandoned row not updated for a week goes and an owed one stays however old,
// and past authority.ObligationMaxRows rows the oldest updated rows go, delivered ones first, then abandoned ones, then owed ones (upstream
// test_old_delivered_rows_pruned and the prune of _delivery_ledger.py)
func TestDeliveriesRecordPrunesSettledRowsAndCapsTheTable(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, d, self := t.Context(), deliveries{st}, st.self()
	for _, id := range []string{"o-old-delivered", "o-old-abandoned", "o-old-failed", "o-recent"} {
		obligRecord(t, st, obligOf(id))
	}
	for _, id := range []string{"o-old-delivered", "o-recent"} {
		if err := d.MarkDelivered(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	obligFail(t, st, "o-old-failed", "boom")
	fencedExec(t, st, `UPDATE delivery_obligations SET state = 'abandoned' WHERE obligation_id = 'o-old-abandoned'`)
	fencedExec(t, st, `UPDATE delivery_obligations SET updated_at = ?
		WHERE obligation_id IN ('o-old-delivered', 'o-old-abandoned', 'o-old-failed')`, now()-authority.ObligationRetention.Seconds()-60)
	obligRecord(t, st, obligOf("o-trigger"))
	for _, id := range []string{"o-old-delivered", "o-old-abandoned"} {
		if obligStored(t, st, id) != nil {
			t.Fatalf("the record kept %s, settled more than a week ago", id)
		}
	}
	for _, id := range []string{"o-old-failed", "o-recent", "o-trigger"} {
		if obligStored(t, st, id) == nil {
			t.Fatalf("the record pruned %s", id)
		}
	}
	base := now() - 7200
	fencedExec(t, st, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i + 1 < ?)
		INSERT INTO delivery_obligations (obligation_id, session_key, platform, chat_id, content, state, attempts, created_at, updated_at, owner)
		SELECT printf('o-fill-%03d', i), 'sk-fill', 'telegram', '42', 'reply', 'pending', 0, ?, ? + i, ? FROM n`,
		authority.ObligationMaxRows-5, base, base, self)
	fencedExec(t, st, `INSERT INTO delivery_obligations (obligation_id, session_key, platform, chat_id, content, state, attempts, created_at,
		updated_at) VALUES ('o-cap-delivered', 'sk', 'telegram', '42', 'reply', 'delivered', 1, ?, ?),
		('o-cap-abandoned', 'sk', 'telegram', '42', 'reply', 'abandoned', 3, ?, ?)`, now()-60, now()-60, now()-30, now()-30)
	full := strconv.Itoa(authority.ObligationMaxRows)
	if count := obligCount(t, st); count != full {
		t.Fatalf("the filled table has %s rows, want %s", count, full)
	}
	for i, pruned := range []string{"o-cap-delivered", "o-recent", "o-cap-abandoned", "o-old-failed", "o-fill-000", "o-fill-001"} {
		obligRecord(t, st, obligOf("o-next-"+strconv.Itoa(i)))
		if obligStored(t, st, pruned) != nil {
			t.Fatalf("record %d kept %s past the cap", i, pruned)
		}
		if count := obligCount(t, st); count != full {
			t.Fatalf("record %d left %s rows, want %s", i, count, full)
		}
	}
	if obligStored(t, st, "o-trigger") == nil || obligStored(t, st, "o-next-5") == nil {
		t.Fatal("the cap pruned a newer owed row before the oldest")
	}
}

// The table of the obligations is the store's own: a store whose table is gone answers a delivery verb with the store's error for it,
// and gets the table back with its index when it opens again, before any verb runs, so the reads and the writes of the ledger work on
// it from then on and no verb ever makes the table inside its own transaction (upstream
// test_a_read_on_a_store_without_the_table_creates_it_outside_any_write_then_reads,
// test_the_table_step_runs_once_per_writer_connection_outside_any_transaction and test_a_new_writer_connection_runs_the_table_step_again)
func TestDeliveriesTableComesBackWhenTheStoreOpens(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, d := t.Context(), deliveries{st}
	obligRecord(t, st, obligOf("o-before"))
	fencedExec(t, st, `DROP TABLE delivery_obligations`)
	if _, err := d.Owners(ctx); !errors.Is(err, fault.ErrPersistence) {
		t.Fatalf("a read of the missing table answered %v, want the store's error for it", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if owners, err := d.Owners(ctx); err != nil || len(owners) != 0 {
		t.Fatalf("Owners of the store opened again = %q, %v, want none", owners, err)
	}
	if count := obligCount(t, st); count != "0" {
		t.Fatalf("the table made again holds %s rows", count)
	}
	indexed := `SELECT COUNT(*) FROM pragma_index_list('delivery_obligations') WHERE name = 'idx_obligations_state'`
	if index := fencedText(t, st, indexed); index != "1" {
		t.Fatalf("the table made again has %s state indexes, want 1", index)
	}
	obligRecord(t, st, obligOf("o-after"))
	obligFail(t, st, "o-after", "boom")
	if failed, err := d.Failed(ctx); err != nil || len(failed) != 1 || failed[0].LastError != "boom" {
		t.Fatalf("Failed after the table came back = %+v, %v", failed, err)
	}
	if owners, err := d.Owners(ctx); err != nil || !slices.Equal(owners, []string{st.self()}) {
		t.Fatalf("Owners after the table came back = %q, %v", owners, err)
	}
}

// Boot sweeps of several processes at once over the same rows of a gone owner claim each row exactly once, with one attempt spent
// (upstream test_concurrent_reboots_claim_each_obligation_once)
func TestDeliveriesBootSweepsAtOnceClaimEachRowOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var stores []*store
	for range 3 {
		st, _ := openTestStore(t, dir)
		stores = append(stores, st)
	}
	gone := endedKey(t, dir)
	var ids []string
	for i := range 12 {
		id := "o-race-" + strconv.Itoa(i)
		obligRecord(t, stores[0], obligOf(id))
		if i%2 == 1 {
			obligAttempting(t, stores[0], id)
		}
		ids = append(ids, id)
	}
	obligOwned(t, stores[0], gone, ids...)
	var sweeps []func() ([]authority.ClaimedObligation, error)
	for i := range 6 {
		d := deliveries{stores[i%len(stores)]}
		sweeps = append(sweeps, func() ([]authority.ClaimedObligation, error) {
			return d.Recover(t.Context(), sessions.DeliverySweep{Dead: []string{gone}})
		})
	}
	owner := map[string]string{}
	for i, claimed := range raced(t, sweeps...) {
		for _, claim := range claimed {
			if _, twice := owner[claim.ID]; twice {
				t.Fatalf("%s was claimed twice", claim.ID)
			}
			if claim.Attempts != 1 {
				t.Fatalf("the claim of %s reads %+v", claim.ID, claim)
			}
			owner[claim.ID] = stores[i%len(stores)].self()
		}
	}
	if len(owner) != len(ids) {
		t.Fatalf("the sweeps claimed %d of %d rows", len(owner), len(ids))
	}
	for id, key := range owner {
		obligIs(t, stores[0], id, authority.ObligationAttempting, 1, key, "")
	}
}

// Every delivery verb waits at most authority.LedgerPatience for the store: a write behind a writer that another connection holds gives
// up with the contention error, and a read that finds every reader held gives up with the end of its wait, each after that patience and
// before the usual write patience, and both land once the store is free (upstream
// test_ledger_writes_reach_the_writer_with_ten_second_patience and test_ledger_reads_wait_ten_seconds_for_the_lock)
func TestDeliveriesVerbsWaitAtMostTheLedgerPatience(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, d := t.Context(), deliveries{st}
	obligRecord(t, st, obligOf("o-wait"))
	obligAttempting(t, st, "o-wait")
	if _, err := d.Owners(ctx); err != nil {
		t.Fatal(err)
	}
	address, err := sqlitex.URI(st.path, "_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	held, err := blocker.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	reader := readerOf(st)
	conns := make([]*sql.Conn, 0, readPool)
	defer func() {
		for _, conn := range conns {
			conn.Close()
		}
	}()
	for range readPool {
		conn, err := reader.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
	}
	due := []authority.RetryDue{{RetryCandidate: authority.RetryCandidate{ID: "o-wait"}}}
	type verb struct {
		name   string
		read   bool
		call   func() error
		err    error
		waited time.Duration
	}
	verbs := []*verb{
		{name: "Record", call: func() error { return d.Record(ctx, obligOf("o-blocked")) }},
		{name: "RecordCrashLeft", call: func() error { return d.RecordCrashLeft(ctx, obligOf("o-left"), time.Time{}) }},
		{name: "MarkAttempting", call: func() error { return d.MarkAttempting(ctx, "o-wait") }},
		{name: "MarkDelivered", call: func() error { return d.MarkDelivered(ctx, "o-wait") }},
		{name: "MarkFailed", call: func() error { return d.MarkFailed(ctx, "o-wait", "boom") }},
		{name: "ReleaseRuntimeClaim", call: func() error { _, err := d.ReleaseRuntimeClaim(ctx, "o-wait", ""); return err }},
		{name: "Recover", call: func() error { _, err := d.Recover(ctx, sessions.DeliverySweep{}); return err }},
		{name: "Retry", call: func() error { _, err := d.Retry(ctx, "telegram", "", time.Time{}, due); return err }},
		{name: "Owners", read: true, call: func() error { _, err := d.Owners(ctx); return err }},
		{name: "Failed", read: true, call: func() error { _, err := d.Failed(ctx); return err }},
		{name: "RetryCandidates", read: true, call: func() error { _, err := d.RetryCandidates(ctx, "telegram", ""); return err }},
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, v := range verbs {
		wg.Go(func() {
			<-start
			began := time.Now()
			v.err = v.call()
			v.waited = time.Since(began)
		})
	}
	close(start)
	wg.Wait()
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	for _, conn := range conns {
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
	conns = nil
	for _, v := range verbs {
		var want error = fault.ErrContention
		if v.read {
			want = context.DeadlineExceeded
		}
		if !errors.Is(v.err, want) {
			t.Errorf("%s with the store held answered %v, want %v", v.name, v.err, want)
		}
		if v.waited < authority.LedgerPatience || v.waited >= writePatience {
			t.Errorf("%s with the store held waited %s, want its patience of %s and less than %s", v.name, v.waited, authority.LedgerPatience,
				writePatience)
		}
	}
	obligRecord(t, st, obligOf("o-blocked"))
	if owners, err := d.Owners(ctx); err != nil || !slices.Equal(owners, []string{st.self()}) {
		t.Fatalf("Owners once the store is free = %q, %v", owners, err)
	}
}
