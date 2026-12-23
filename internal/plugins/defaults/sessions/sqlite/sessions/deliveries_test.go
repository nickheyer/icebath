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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// obligOf returns a test obligation for telegram chat 42 under sk-<id> with no thread or profile.
func obligOf(id string) authority.Obligation {
	return authority.Obligation{ID: id, SessionKey: "sk-" + id, Platform: "telegram", Chat: "42", Content: "reply " + id}
}

// obligAs returns obligation with its normalized profile.
func obligAs(obligation authority.Obligation) authority.Obligation {
	obligation.Profile = authority.ObligationProfile(obligation.Profile)
	return obligation
}

// obligRecord records an obligation and fails the test on error.
func obligRecord(t *testing.T, st *store, obligation authority.Obligation) {
	t.Helper()
	if err := (deliveries{st}).Record(t.Context(), obligation); err != nil {
		t.Fatalf("Record(%s): %v", obligation.ID, err)
	}
}

// obligFail marks an obligation failed with failure and fails the test on error.
func obligFail(t *testing.T, st *store, id, failure string) {
	t.Helper()
	if err := (deliveries{st}).MarkFailed(t.Context(), id, failure); err != nil {
		t.Fatalf("MarkFailed(%s): %v", id, err)
	}
}

// obligAttempting marks an obligation attempting and fails the test on error.
func obligAttempting(t *testing.T, st *store, id string) {
	t.Helper()
	if err := (deliveries{st}).MarkAttempting(t.Context(), id); err != nil {
		t.Fatalf("MarkAttempting(%s): %v", id, err)
	}
}

// obligOwned updates the owner column for ids (storing NULL when empty).
func obligOwned(t *testing.T, st *store, owner string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		fencedExec(t, st, `UPDATE delivery_obligations SET owner = NULLIF(?, '') WHERE obligation_id = ?`, owner, id)
	}
}

// obligStored returns the stored delivery_obligations row for id, or nil if absent, failing the test on query error.
func obligStored(t *testing.T, st *store, id string) *obligRow {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	rows, err := queryOblig(t.Context(), db, `SELECT `+obligColumns+` FROM delivery_obligations WHERE obligation_id = ?`, id)
	if err != nil {
		t.Fatalf("querying %s: %v", id, err)
	}
	if len(rows) == 0 {
		return nil
	}
	return &rows[0]
}

// obligIs asserts that id matches the expected state, attempt count, owner, and error message.
func obligIs(t *testing.T, st *store, id string, state authority.ObligationState, attempts int, owner, failure string) {
	t.Helper()
	row := obligStored(t, st, id)
	if row == nil || row.state != state || row.attempts != attempts || row.owner != owner || row.failure != failure {
		t.Fatalf("%s row = %+v, want state=%s attempts=%d owner=%q err=%q", id, row, state, attempts, owner, failure)
	}
}

// obligCount returns total rows in delivery_obligations.
func obligCount(t *testing.T, st *store) string {
	t.Helper()
	return fencedText(t, st, `SELECT COUNT(*) FROM delivery_obligations`)
}

// obligRecover runs Recover and fails the test on error.
func obligRecover(t *testing.T, st *store, sweep sessions.DeliverySweep) []authority.ClaimedObligation {
	t.Helper()
	claimed, err := (deliveries{st}).Recover(t.Context(), sweep)
	if err != nil {
		t.Fatalf("Recover(%+v): %v", sweep, err)
	}
	return claimed
}

// obligRetry runs Retry for the platform and profile and fails the test on error.
func obligRetry(t *testing.T, st *store, platform, profile string, when time.Time, due ...authority.RetryDue) []authority.ClaimedObligation {
	t.Helper()
	claimed, err := (deliveries{st}).Retry(t.Context(), platform, profile, when, due)
	if err != nil {
		t.Fatalf("Retry(%s, %q): %v", platform, profile, err)
	}
	return claimed
}

// obligCandidates returns RetryCandidates and fails the test on error.
func obligCandidates(t *testing.T, st *store, platform, profile string) []authority.RetryCandidate {
	t.Helper()
	candidates, err := (deliveries{st}).RetryCandidates(t.Context(), platform, profile)
	if err != nil {
		t.Fatalf("RetryCandidates(%s, %q): %v", platform, profile, err)
	}
	return candidates
}

// obligDue builds a RetryDue item from the stored obligation row at due.
func obligDue(t *testing.T, st *store, id string, at time.Time) authority.RetryDue {
	t.Helper()
	row := obligStored(t, st, id)
	if row == nil {
		t.Fatalf("missing row %s", id)
	}
	return authority.RetryDue{RetryCandidate: authority.RetryCandidate{ID: id, Updated: fromSeconds(row.updated), LastError: row.failure,
		Attempts: row.attempts}, NotBefore: at}
}

// obligIDs returns claimed obligation IDs in slice order.
func obligIDs(claims []authority.ClaimedObligation) []string {
	out := []string{}
	for _, claim := range claims {
		out = append(out, claim.ID)
	}
	return out
}

// Record creates a pending obligation owned by this process, normalizes profiles, truncates errors to 500 chars, advances updated_at past future stamps, and validates before writing.
func TestDeliveriesRecordAPendingRowBeforeTheSend(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, d, self := t.Context(), deliveries{st}, st.self()
	plain := obligOf("o-plain")
	obligRecord(t, st, plain)
	row := obligStored(t, st, "o-plain")
	if row == nil || row.obligation != obligAs(plain) || row.state != authority.ObligationPending || row.attempts != 0 || row.owner != self ||
		row.failure != "" || row.created != row.updated || !delegRecent(fromSeconds(row.created)) {
		t.Fatalf("recorded row = %+v", row)
	}
	kinds := fencedText(t, st, `SELECT typeof(thread_id) || ' ' || typeof(last_error) FROM delivery_obligations WHERE obligation_id = 'o-plain'`)
	if kinds != "null null" {
		t.Fatalf("empty thread/error types = %s, want null null", kinds)
	}
	for id, profile := range map[string]string{"o-bot": " bot ", "o-spaces": "  ", "o-default": "default"} {
		threaded := obligOf(id)
		threaded.Thread, threaded.Profile = "7", profile
		obligRecord(t, st, threaded)
		row := obligStored(t, st, id)
		if row == nil || row.obligation.Thread != "7" || row.obligation.Profile != authority.ObligationProfile(profile) {
			t.Fatalf("row with profile %q = %+v", profile, row)
		}
	}
	if profile := obligStored(t, st, "o-bot").obligation.Profile; profile != "bot" {
		t.Fatalf("trimmed profile stored as %q", profile)
	}
	if profile := obligStored(t, st, "o-spaces").obligation.Profile; profile != authority.ObligationDefaultProfile {
		t.Fatalf("blank profile stored as %q", profile)
	}

	obligFail(t, st, "o-plain", strings.Repeat("x", 600))
	obligIs(t, st, "o-plain", authority.ObligationFailed, 0, self, strings.Repeat("x", authority.ObligationErrorMax))
	ahead := now() + 3600
	fencedExec(t, st, `UPDATE delivery_obligations SET attempts = 2, owner = 'gone', updated_at = ? WHERE obligation_id = 'o-plain'`, ahead)
	obligRecord(t, st, plain)
	obligIs(t, st, "o-plain", authority.ObligationPending, 0, self, "")
	if again := obligStored(t, st, "o-plain"); !(again.updated > ahead) || !delegRecent(fromSeconds(again.created)) {
		t.Fatalf("re-recording stamped (%f, %f), want recent created and updated > %f", again.created, again.updated, ahead)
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
		t.Fatalf("empty error stored as %s, want null", kind)
	}
	if after := obligStored(t, st, "o-plain").updated; !(after > before) {
		t.Fatalf("mark updated timestamp = %f, want > %f", after, before)
	}
	if err := d.MarkDelivered(ctx, "o-missing"); err != nil || obligStored(t, st, "o-missing") != nil {
		t.Fatalf("missing ID MarkDelivered = %v", err)
	}

	count := obligCount(t, st)
	for field, obligation := range map[string]authority.Obligation{
		"obligation_id": {SessionKey: "sk", Platform: "telegram", Chat: "42", Content: "reply"},
		"session_key":   {ID: "o-refused", Platform: "telegram", Chat: "42", Content: "reply"},
		"platform":      {ID: "o-refused", SessionKey: "sk", Chat: "42", Content: "reply"},
		"chat_id":       {ID: "o-refused", SessionKey: "sk", Platform: "telegram", Content: "reply"},
	} {
		delegRefused(t, d.Record(ctx, obligation), field, "record missing "+field)
		delegRefused(t, d.RecordCrashLeft(ctx, obligation, time.Time{}), field, "crash-left record missing "+field)
	}
	wide := obligOf(strings.Repeat("o", authority.IdentityMax+1))
	delegRefused(t, d.Record(ctx, wide), "obligation_id", "record with oversized ID")
	delegRefused(t, d.MarkAttempting(ctx, ""), "obligation_id", "MarkAttempting missing ID")
	delegRefused(t, d.MarkDelivered(ctx, ""), "obligation_id", "MarkDelivered missing ID")
	delegRefused(t, d.MarkFailed(ctx, "", "boom"), "obligation_id", "MarkFailed missing ID")
	_, err := d.ReleaseRuntimeClaim(ctx, "", "")
	delegRefused(t, err, "obligation_id", "ReleaseRuntimeClaim missing ID")
	_, err = d.RetryCandidates(ctx, "", "")
	delegRefused(t, err, "platform", "RetryCandidates missing platform")
	_, err = d.Retry(ctx, "", "", time.Time{}, []authority.RetryDue{{RetryCandidate: authority.RetryCandidate{ID: "o-plain"}}})
	delegRefused(t, err, "platform", "Retry missing platform")
	if after := obligCount(t, st); after != count {
		t.Fatalf("refused calls left %s rows, want %s", after, count)
	}
}

// Processes without a process key fail Record and Recover with ErrNoProcess after input validation, and return empty results from read/release methods without touching the store.
func TestDeliveriesProcessWithoutAKeyOwnsNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	keyless := deliveries{&store{registry: &sessions.Registry{}}}
	delegRefused(t, keyless.Record(ctx, authority.Obligation{}), "obligation_id", "keyless record missing ID")
	if err := keyless.Record(ctx, obligOf("o-keyless")); !errors.Is(err, sessions.ErrNoProcess) {
		t.Fatalf("keyless Record = %v, want ErrNoProcess", err)
	}
	if claimed, err := keyless.Recover(ctx, sessions.DeliverySweep{}); claimed != nil || !errors.Is(err, sessions.ErrNoProcess) {
		t.Fatalf("keyless Recover = %v, %v", obligIDs(claimed), err)
	}
	if released, err := keyless.ReleaseRuntimeClaim(ctx, "o-keyless", "gone"); released || err != nil {
		t.Fatalf("keyless ReleaseRuntimeClaim = %v, %v", released, err)
	}
	if candidates, err := keyless.RetryCandidates(ctx, "telegram", ""); candidates != nil || err != nil {
		t.Fatalf("keyless RetryCandidates = %v, %v", candidates, err)
	}
	due := []authority.RetryDue{{RetryCandidate: authority.RetryCandidate{ID: "o-keyless"}}}
	if claimed, err := keyless.Retry(ctx, "telegram", "", time.Time{}, due); claimed != nil || err != nil {
		t.Fatalf("keyless Retry = %v, %v", obligIDs(claimed), err)
	}
	if failed, err := keyless.Failed(ctx); failed != nil || err != nil {
		t.Fatalf("keyless Failed = %v, %v", failed, err)
	}
}

// Owners returns distinct owners across pending obligations, while Failed and RetryCandidates filter to the current process, platform, and trimmed profile.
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
		t.Fatalf("second process Failed = %+v, %v, want %+v", failed, err, wantFailed)
	}
	if none, err := (deliveries{first}).Failed(ctx); err != nil || len(none) != 0 {
		t.Fatalf("first process Failed = %+v, %v, want empty", none, err)
	}
	for _, profile := range []string{"bot", " bot "} {
		candidates := obligCandidates(t, second, "telegram", profile)
		if len(candidates) != 1 || candidates[0].ID != "o-mine" || !candidates[0].Updated.Equal(fromSeconds(row.updated)) ||
			candidates[0].LastError != cut || candidates[0].Attempts != 0 {
			t.Fatalf("candidates for profile %q = %+v", profile, candidates)
		}
	}
	for what, reader := range map[string]struct {
		st                *store
		platform, profile string
	}{
		"wrong profile":  {second, "telegram", ""},
		"other platform": {second, "slack", "bot"},
		"other process":  {first, "telegram", "bot"},
	} {
		if candidates := obligCandidates(t, reader.st, reader.platform, reader.profile); len(candidates) != 0 {
			t.Fatalf("candidates for %s = %+v, want empty", what, candidates)
		}
	}
}

// RecordCrashLeft records unowned attempting replies idempotently unless deduplicated by session_key and content at or after since, then Recover claims them.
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
		t.Fatalf("deduplicated crash-left reply was inserted: %v", err)
	}
	fresh := authority.Obligation{ID: "o-crash-2", SessionKey: "sk-new", Platform: "telegram", Chat: "42", Thread: "7", Content: "hello"}
	if err := d.RecordCrashLeft(ctx, fresh, since); err != nil {
		t.Fatal(err)
	}
	obligIs(t, st, "o-crash-2", authority.ObligationAttempting, 0, "", "")
	if kind := fencedText(t, st, `SELECT typeof(owner) FROM delivery_obligations WHERE obligation_id = 'o-crash-2'`); kind != "null" {
		t.Fatalf("crash-left owner column type = %s, want null", kind)
	}
	if row := obligStored(t, st, "o-crash-2"); row.obligation != obligAs(fresh) || !delegRecent(fromSeconds(row.created)) {
		t.Fatalf("crash-left row = %+v", row)
	}
	other := fresh
	other.Content = "other"
	if err := d.RecordCrashLeft(ctx, other, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if content := obligStored(t, st, "o-crash-2").obligation.Content; content != "hello" {
		t.Fatalf("duplicate RecordCrashLeft overwrote content to %q", content)
	}
	zero := again
	zero.ID = "o-crash-zero"
	if err := d.RecordCrashLeft(ctx, zero, time.Time{}); err != nil || obligStored(t, st, "o-crash-zero") != nil {
		t.Fatalf("RecordCrashLeft with zero since duplicated existing reply: %v", err)
	}
	if err := d.RecordCrashLeft(ctx, again, time.Now().Add(time.Hour)); err != nil || obligStored(t, st, "o-crash-1") == nil {
		t.Fatalf("RecordCrashLeft before cutoff was skipped: %v", err)
	}
	owners, err := d.Owners(ctx)
	want := []string{"", self}
	slices.Sort(want)
	if err != nil || !slices.Equal(owners, want) {
		t.Fatalf("Owners = %q, %v, want %q", owners, err, want)
	}
	claimed := obligRecover(t, st, sessions.DeliverySweep{})
	if !slices.Equal(obligIDs(claimed), []string{"o-crash-2", "o-crash-1"}) {
		t.Fatalf("Recover = %v, want both crash-left rows", obligIDs(claimed))
	}
	for _, claim := range claimed {
		if !claim.NeedsMarker || claim.Marker != "" || claim.Attempts != 1 || claim.Content != "hello" || claim.Runtime || claim.Adopted {
			t.Fatalf("crash-left claim = %+v", claim)
		}
		obligIs(t, st, claim.ID, authority.ObligationAttempting, 1, self, "")
	}
	if claimed[0].Thread != "7" {
		t.Fatalf("crash-left claim lost thread: %+v", claimed[0])
	}
	obligIs(t, st, "o-ledgered", authority.ObligationPending, 0, self, "")
}

// ReleaseRuntimeClaim returns only this process's attempting rows back to failed and refunds attempts without going below zero.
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
		t.Fatalf("non-owner released claim: %v, %v", released, err)
	}
	obligIs(t, me, "o-run", authority.ObligationAttempting, 1, me.self(), "")
	if released, err := mine.ReleaseRuntimeClaim(ctx, "o-run", "adapter gone"); err != nil || !released {
		t.Fatalf("owner failed to release claim: %v, %v", released, err)
	}
	obligIs(t, me, "o-run", authority.ObligationFailed, 0, me.self(), "adapter gone")
	failed, err := mine.Failed(ctx)
	if err != nil || len(failed) != 1 || failed[0].LastError != "adapter gone" || failed[0].Attempts != 0 {
		t.Fatalf("Failed after release = %+v, %v", failed, err)
	}
	if released, err := mine.ReleaseRuntimeClaim(ctx, "o-run", ""); err != nil || released {
		t.Fatalf("failed row released again: %v, %v", released, err)
	}
	obligAttempting(t, me, "o-run")
	if released, err := mine.ReleaseRuntimeClaim(ctx, "o-run", ""); err != nil || !released {
		t.Fatalf("zero-attempt release = %v, %v", released, err)
	}
	obligIs(t, me, "o-run", authority.ObligationFailed, 0, me.self(), "")
	if released, err := mine.ReleaseRuntimeClaim(ctx, "o-missing", "adapter gone"); err != nil || released {
		t.Fatalf("missing ID release = %v, %v", released, err)
	}
}

// Recover claims pending rows from gone owners oldest-first while skipping live owners (including self) and rows updated concurrently.
// During runtime, Retry skips boot-claimed attempting rows until a subsequent crash passes them to the next Recover sweep.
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
		t.Fatalf("Recover = %v", obligIDs(claimed))
	}
	if plain := (authority.ClaimedObligation{Obligation: obligAs(obligOf("o-plain")), Attempts: 1}); claimed[0] != plain {
		t.Fatalf("plain claim = %+v, want %+v", claimed[0], plain)
	}
	for i, failure := range []string{"boom", ""} {
		if c := claimed[i+1]; !c.NeedsMarker || c.Marker != "" || c.Attempts != 1 || c.LastError != failure || c.Runtime || c.Adopted {
			t.Fatalf("claim %s = %+v", c.ID, c)
		}
	}
	obligIs(t, sweeper, "o-plain", authority.ObligationAttempting, 1, sweeper.self(), "")
	obligIs(t, sweeper, "o-failed", authority.ObligationAttempting, 1, sweeper.self(), "boom")
	obligIs(t, sweeper, "o-attempting", authority.ObligationAttempting, 1, sweeper.self(), "")
	obligIs(t, sweeper, "o-again", authority.ObligationPending, 0, live.self(), "")
	obligIs(t, sweeper, "o-live", authority.ObligationPending, 0, live.self(), "")
	obligIs(t, sweeper, "o-self", authority.ObligationPending, 0, sweeper.self(), "")
	if row := obligStored(t, sweeper, "o-plain"); !delegRecent(fromSeconds(row.updated)) {
		t.Fatalf("claim did not update timestamp: %+v", row)
	}
	owners, err = (deliveries{sweeper}).Owners(ctx)
	want = []string{live.self(), sweeper.self()}
	slices.Sort(want)
	if err != nil || !slices.Equal(owners, want) {
		t.Fatalf("Owners after sweep = %q, %v, want %q", owners, err, want)
	}
	if again := obligRecover(t, live, sessions.DeliverySweep{Dead: []string{gone}}); len(again) != 0 {
		t.Fatalf("second Recover claimed %v", obligIDs(again))
	}
	if candidates := obligCandidates(t, sweeper, "telegram", ""); len(candidates) != 0 {
		t.Fatalf("boot claims returned as runtime candidates: %+v", candidates)
	}
	if retried := obligRetry(t, sweeper, "telegram", "", time.Time{}, obligDue(t, sweeper, "o-failed", time.Time{})); len(retried) != 0 {
		t.Fatalf("runtime Retry claimed active boot claim: %v", obligIDs(retried))
	}
	third, _ := openTestStore(t, dir)
	retaken := obligRecover(t, third, sessions.DeliverySweep{Dead: []string{sweeper.self()}})
	if !slices.Equal(obligIDs(retaken), []string{"o-plain", "o-failed", "o-attempting", "o-self"}) {
		t.Fatalf("next Recover = %v", obligIDs(retaken))
	}
	if c := retaken[0]; !c.NeedsMarker || c.Marker != "" || c.Attempts != 2 {
		t.Fatalf("abandoned plain claim retaken as %+v, want marker and attempt 2", c)
	}
	if c := retaken[3]; c.NeedsMarker || c.Attempts != 1 {
		t.Fatalf("unsent pending row retaken as %+v, want empty marker and attempt 1", c)
	}
	obligIs(t, third, "o-plain", authority.ObligationAttempting, 2, third.self(), "")
}

// Recover abandons stale or spent rows from gone owners regardless of filters and skips unreachable targets without burning attempts.
func TestDeliveriesBootSweepAbandonsStaleRowsAndKeepsToItsConnections(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	gone := endedKey(t, dir)
	self := st.self()
	if sweep := (sessions.DeliverySweep{Dead: []string{gone}}); !sweep.Gone("") || !sweep.Gone(gone) || sweep.Gone(self) ||
		!sweep.Reaches("any", "any") {
		t.Fatalf("sweep %+v misclassified owner/target", sweep)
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
			t.Fatalf("sweep %+v unexpectedly claimed %v", sweep, obligIDs(claimed))
		}
	}
	obligIs(t, st, "o-stale", authority.ObligationAbandoned, 0, gone, "")
	for id, updated := range untouched {
		obligIs(t, st, id, authority.ObligationPending, 0, gone, "")
		if row := obligStored(t, st, id); row.updated != updated {
			t.Fatalf("unreached sweep stamped %s", id)
		}
	}
	if owners, err := (deliveries{st}).Owners(t.Context()); err != nil || !slices.Equal(owners, []string{gone}) {
		t.Fatalf("Owners = %q, %v, want gone owner of skipped rows", owners, err)
	}
	claimed := obligRecover(t, st, sessions.DeliverySweep{Dead: []string{gone},
		Targets: []sessions.DeliveryTarget{{Platform: "slack", Profile: ""}, {Platform: "telegram", Profile: " bot "}}})
	if !slices.Equal(obligIDs(claimed), []string{"o-slack", "o-bot"}) || claimed[0].Platform != "slack" || claimed[1].Profile != "bot" {
		t.Fatalf("matching target sweep = %+v", claimed)
	}

	obligRecord(t, st, obligOf("o-away"))
	obligAttempting(t, st, "o-away")
	for range authority.ObligationMaxAttempts + 2 {
		obligOwned(t, st, gone, "o-away")
		if away := obligRecover(t, st, sessions.DeliverySweep{Dead: []string{gone}, Platforms: []string{"discord"}}); len(away) != 0 {
			t.Fatalf("filtered sweep took unreachable row: %v", obligIDs(away))
		}
	}
	obligIs(t, st, "o-away", authority.ObligationAttempting, 0, gone, "")
	back := obligRecover(t, st, sessions.DeliverySweep{Dead: []string{gone}, Platforms: []string{"telegram"}})
	if !slices.Equal(obligIDs(back), []string{"o-away"}) || back[0].Attempts != 1 || !back[0].NeedsMarker {
		t.Fatalf("sweep after platform return = %+v", back)
	}

	obligRecord(t, st, obligOf("o-late"))
	obligOwned(t, st, gone, "o-late")
	later := time.Now().Add(authority.ObligationStaleAfter + time.Minute)
	if late := obligRecover(t, st, sessions.DeliverySweep{Now: later, Dead: []string{gone}}); len(late) != 0 {
		t.Fatalf("stale row claimed after 24h: %v", obligIDs(late))
	}
	obligIs(t, st, "o-late", authority.ObligationAbandoned, 0, gone, "")
}

// Recover retries a gone owner's obligation up to ObligationMaxAttempts and abandons it once exhausted.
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
			t.Fatalf("Recover attempt %d = %+v", attempt, claimed)
		}
		obligOwned(t, st, gone, "o-spent")
	}
	obligFail(t, st, "o-spent", "boom")
	if claimed := obligRecover(t, st, sessions.DeliverySweep{Dead: []string{gone}}); len(claimed) != 0 {
		t.Fatalf("exhausted row claimed again: %+v", claimed)
	}
	obligIs(t, st, "o-spent", authority.ObligationAbandoned, authority.ObligationMaxAttempts, gone, "boom")
	if owners, err := (deliveries{st}).Owners(t.Context()); err != nil || len(owners) != 0 {
		t.Fatalf("Owners after abandonment = %q, %v, want empty", owners, err)
	}
}

// Flood-rejected obligations from gone owners are adopted without spending attempts during the rate-limit backoff and claimed with flood markers once the wait expires.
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
		t.Fatalf("Recover inside flood wait = %v", obligIDs(adopted))
	}
	for i, wait := range []time.Duration{30 * time.Second, 7 * time.Second} {
		row, c := rows[i], adopted[i]
		if !c.Adopted || !c.NotBefore.Equal(fromSeconds(row.updated).Add(wait)) || c.Attempts != 0 || c.NeedsMarker || c.Marker != "" ||
			c.Runtime || c.LastError != row.failure {
			t.Fatalf("adopting %s = %+v, want wait %s", c.ID, c, wait)
		}
		obligIs(t, first, c.ID, authority.ObligationFailed, 0, first.self(), row.failure)
		if stored := obligStored(t, first, c.ID); stored.updated != row.updated {
			t.Fatalf("adopting %s modified updated timestamp", c.ID)
		}
	}
	failed, err := (deliveries{first}).Failed(t.Context())
	if err != nil || len(failed) != 2 || failed[0].LastError != "flood_control:30" || failed[1].Attempts != 0 {
		t.Fatalf("adopter Failed = %+v, %v", failed, err)
	}
	claimed := obligRecover(t, second, sessions.DeliverySweep{Now: fromSeconds(rows[0].updated).Add(31 * time.Second),
		Dead: []string{first.self()}})
	if !slices.Equal(obligIDs(claimed), []string{"o-flood", "o-wording"}) {
		t.Fatalf("Recover after flood wait = %v", obligIDs(claimed))
	}
	for i, c := range claimed {
		if c.Adopted || !c.NeedsMarker || c.Marker != authority.ObligationFloodMarker || c.Attempts != 1 || !c.NotBefore.IsZero() ||
			c.LastError != rows[i].failure {
			t.Fatalf("claiming %s after flood wait = %+v", c.ID, c)
		}
		obligIs(t, second, c.ID, authority.ObligationAttempting, 1, second.self(), "")
	}
}

// Retry claims due unchanged failed rows for this process with reconnect or flood markers, skips unready or modified rows, and deduplicates duplicates.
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
		t.Fatalf("candidates = %+v", candidates)
	}
	start := time.Now()
	var due []authority.RetryDue
	for i, candidate := range candidates {
		if candidate.ID != failures[i][0] || candidate.LastError != failures[i][1] || candidate.Attempts != 0 ||
			!candidate.Updated.Equal(fromSeconds(obligStored(t, st, candidate.ID).updated)) {
			t.Fatalf("candidate %d = %+v", i, candidate)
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
		t.Fatalf("runtime Retry = %v", obligIDs(claimed))
	}
	if c := claimed[0]; c.Obligation != obligAs(obligOf("o-due")) || !c.NeedsMarker || c.Marker != authority.ObligationReconnectedMarker ||
		!c.Runtime || c.LastError != "send_path_degraded" || c.Attempts != 1 || c.Adopted {
		t.Fatalf("o-due claim = %+v", c)
	}
	if c := claimed[1]; c.Marker != authority.ObligationFloodMarker || c.LastError != "flood_control:5" || !c.Runtime || c.Attempts != 1 {
		t.Fatalf("o-flood claim = %+v", c)
	}
	obligIs(t, st, "o-due", authority.ObligationAttempting, 1, self, "")
	obligIs(t, st, "o-flood", authority.ObligationAttempting, 1, self, "")
	obligIs(t, st, "o-later", authority.ObligationFailed, 0, self, "boom")
	obligIs(t, st, "o-moved", authority.ObligationFailed, 0, self, "boom")
	failed, err := d.Failed(ctx)
	if err != nil || len(failed) != 2 || failed[0].LastError != "boom" || failed[1].LastError != "boom" {
		t.Fatalf("Failed after runtime Retry = %+v, %v", failed, err)
	}
	if again := obligRetry(t, st, "telegram", "", start.Add(time.Second), due...); len(again) != 0 {
		t.Fatalf("duplicate Retry claimed %v again", obligIDs(again))
	}
	later := obligRetry(t, st, "telegram", "", due[1].NotBefore, due[1], due[1])
	if !slices.Equal(obligIDs(later), []string{"o-later"}) || later[0].Marker != authority.ObligationReconnectedMarker ||
		later[0].Attempts != 1 {
		t.Fatalf("Retry at o-later due time = %+v", later)
	}
	if released, err := d.ReleaseRuntimeClaim(ctx, "o-due", "send_path_degraded"); err != nil || !released {
		t.Fatalf("failed to release o-due claim: %v, %v", released, err)
	}
	obligIs(t, st, "o-due", authority.ObligationFailed, 0, self, "send_path_degraded")
	back := obligCandidates(t, st, "telegram", "")
	if len(back) != 2 || back[0].ID != "o-due" || back[0].LastError != "send_path_degraded" || back[0].Attempts != 0 || back[1].ID != "o-moved" {
		t.Fatalf("candidates after release = %+v", back)
	}
	retaken := obligRetry(t, st, "telegram", "", time.Time{}, authority.RetryDue{RetryCandidate: back[0]})
	if !slices.Equal(obligIDs(retaken), []string{"o-due"}) || retaken[0].Attempts != 1 {
		t.Fatalf("released row retaken as %+v", retaken)
	}
	if none := obligRetry(t, st, "telegram", "", time.Time{}); len(none) != 0 {
		t.Fatalf("empty runtime Retry claimed %v", obligIDs(none))
	}
}

// Retry isolates by owner, platform, and profile, ignores delivered rows, and abandons spent or stale rows belonging to this process.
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
	// o-old predates the others by over a day, so oldest-first ordering puts it first.
	if !slices.Equal(ids, []string{"o-old", "o-cap", "o-sent"}) {
		t.Fatalf("candidates = %v, want [o-old o-cap o-sent] oldest first", ids)
	}
	var foreign []authority.RetryDue
	for _, id := range []string{"o-theirs", "o-unowned", "o-reused", "o-reviewer", "o-slack"} {
		foreign = append(foreign, obligDue(t, st, id, time.Time{}))
	}
	if taken := obligRetry(t, st, "telegram", "", time.Time{}, foreign...); len(taken) != 0 {
		t.Fatalf("runtime Retry claimed foreign rows %v", obligIDs(taken))
	}
	obligIs(t, st, "o-theirs", authority.ObligationFailed, authority.ObligationMaxAttempts, other.self(), "send_path_degraded")
	obligIs(t, st, "o-unowned", authority.ObligationFailed, 0, "", "send_path_degraded")
	obligIs(t, st, "o-reused", authority.ObligationFailed, 0, reused, "send_path_degraded")
	obligIs(t, st, "o-reviewer", authority.ObligationFailed, 0, self, "send_path_degraded")
	obligIs(t, st, "o-slack", authority.ObligationFailed, 0, self, "send_path_degraded")
	far := time.Now().Add(time.Hour)
	if spent := obligRetry(t, st, "telegram", "", time.Time{}, obligDue(t, st, "o-cap", far), obligDue(t, st, "o-old", far)); len(spent) != 0 {
		t.Fatalf("runtime Retry claimed spent rows %v", obligIDs(spent))
	}
	obligIs(t, st, "o-cap", authority.ObligationAbandoned, authority.ObligationMaxAttempts, self, "send_path_degraded")
	obligIs(t, st, "o-old", authority.ObligationAbandoned, 0, self, "send_path_degraded")
	scoped := obligRetry(t, st, "telegram", " reviewer ", time.Time{}, obligDue(t, st, "o-reviewer", time.Time{}))
	if !slices.Equal(obligIDs(scoped), []string{"o-reviewer"}) || scoped[0].Profile != "reviewer" {
		t.Fatalf("reviewer sweep = %+v", scoped)
	}
	onSlack := obligRetry(t, st, "slack", "", time.Time{}, obligDue(t, st, "o-slack", time.Time{}))
	if !slices.Equal(obligIDs(onSlack), []string{"o-slack"}) {
		t.Fatalf("slack sweep = %v", obligIDs(onSlack))
	}
	if again := obligRetry(t, st, "slack", "", time.Time{}, obligDue(t, st, "o-slack", time.Time{})); len(again) != 0 {
		t.Fatalf("attempting row claimed again: %v", obligIDs(again))
	}
	if sent := obligRetry(t, st, "telegram", "", time.Time{}, obligDue(t, st, "o-sent", time.Time{})); len(sent) != 1 {
		t.Fatalf("o-sent sweep = %v", obligIDs(sent))
	}
	if err := (deliveries{st}).MarkDelivered(ctx, "o-sent"); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE delivery_obligations SET last_error = 'send_path_degraded' WHERE obligation_id = 'o-sent'`)
	if again := obligRetry(t, st, "telegram", "", time.Time{}, obligDue(t, st, "o-sent", time.Time{})); len(again) != 0 {
		t.Fatalf("delivered row claimed again: %v", obligIDs(again))
	}
	obligIs(t, st, "o-sent", authority.ObligationDelivered, 1, self, "send_path_degraded")
}

// Record prunes settled rows past one week and enforces ObligationMaxRows (delivered first, then abandoned, then oldest pending rows).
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
			t.Fatalf("Record retained stale settled row %s", id)
		}
	}
	for _, id := range []string{"o-old-failed", "o-recent", "o-trigger"} {
		if obligStored(t, st, id) == nil {
			t.Fatalf("Record pruned pending row %s", id)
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
		t.Fatalf("row count = %s, want %s", count, full)
	}
	for i, pruned := range []string{"o-cap-delivered", "o-recent", "o-cap-abandoned", "o-old-failed", "o-fill-000", "o-fill-001"} {
		obligRecord(t, st, obligOf("o-next-"+strconv.Itoa(i)))
		if obligStored(t, st, pruned) != nil {
			t.Fatalf("record %d retained %s past cap", i, pruned)
		}
		if count := obligCount(t, st); count != full {
			t.Fatalf("record %d left %s rows, want %s", i, count, full)
		}
	}
	if obligStored(t, st, "o-trigger") == nil || obligStored(t, st, "o-next-5") == nil {
		t.Fatal("row cap pruned newer pending row before oldest")
	}
}

// Queries against a missing delivery_obligations table fail with ErrPersistence until reopening recreates the table and its state index.
func TestDeliveriesTableComesBackWhenTheStoreOpens(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx, d := t.Context(), deliveries{st}
	obligRecord(t, st, obligOf("o-before"))
	fencedExec(t, st, `DROP TABLE delivery_obligations`)
	if _, err := d.Owners(ctx); !errors.Is(err, fault.ErrPersistence) {
		t.Fatalf("missing table query = %v, want ErrPersistence", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if owners, err := d.Owners(ctx); err != nil || len(owners) != 0 {
		t.Fatalf("reopened Owners = %q, %v, want empty", owners, err)
	}
	if count := obligCount(t, st); count != "0" {
		t.Fatalf("recreated table contains %s rows", count)
	}
	indexed := `SELECT COUNT(*) FROM pragma_index_list('delivery_obligations') WHERE name = 'idx_obligations_state'`
	if index := fencedText(t, st, indexed); index != "1" {
		t.Fatalf("recreated table has %s state indexes, want 1", index)
	}
	obligRecord(t, st, obligOf("o-after"))
	obligFail(t, st, "o-after", "boom")
	if failed, err := d.Failed(ctx); err != nil || len(failed) != 1 || failed[0].LastError != "boom" {
		t.Fatalf("Failed after table recreation = %+v, %v", failed, err)
	}
	if owners, err := d.Owners(ctx); err != nil || !slices.Equal(owners, []string{st.self()}) {
		t.Fatalf("Owners after table recreation = %q, %v", owners, err)
	}
}

// Concurrent boot Recover sweeps over stale obligations claim each row exactly once with one attempt spent.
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
				t.Fatalf("claim %s = %+v", claim.ID, claim)
			}
			owner[claim.ID] = stores[i%len(stores)].self()
		}
	}
	if len(owner) != len(ids) {
		t.Fatalf("sweeps claimed %d of %d rows", len(owner), len(ids))
	}
	for id, key := range owner {
		obligIs(t, stores[0], id, authority.ObligationAttempting, 1, key, "")
	}
}

// Delivery writes and reads respect authority.LedgerPatience under lock contention and succeed once locks release.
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
			t.Errorf("%s while locked = %v, want %v", v.name, v.err, want)
		}
		if v.waited < authority.LedgerPatience || v.waited >= writePatience {
			t.Errorf("%s while locked waited %s, want >= %s and < %s", v.name, v.waited, authority.LedgerPatience,
				writePatience)
		}
	}
	obligRecord(t, st, obligOf("o-blocked"))
	if owners, err := d.Owners(ctx); err != nil || !slices.Equal(owners, []string{st.self()}) {
		t.Fatalf("Owners after lock release = %q, %v", owners, err)
	}
}
