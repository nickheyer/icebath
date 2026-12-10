package sessions

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// endedKey returns the key of a process of the settings folder dir that joined the process list and left it again, which every store
// judges gone
func endedKey(t *testing.T, dir string) string {
	t.Helper()
	self, err := running.Join(dir, running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	key := self.Key()
	if err := self.Close(); err != nil {
		t.Fatal(err)
	}
	return key
}

// raced runs each call on a goroutine of its own, all released at once, and returns what each answered in the order given. A call that
// fails fails the test
func raced[T any](t *testing.T, calls ...func() (T, error)) []T {
	t.Helper()
	start := make(chan struct{})
	got := make([]T, len(calls))
	failed := make([]error, len(calls))
	var wg sync.WaitGroup
	for i, call := range calls {
		wg.Go(func() {
			<-start
			got[i], failed[i] = call()
		})
	}
	close(start)
	wg.Wait()
	if err := errors.Join(failed...); err != nil {
		t.Fatal(err)
	}
	return got
}

// oneWinner returns the index of the one take that won, and fails the test unless exactly one did
func oneWinner(t *testing.T, won []bool) int {
	t.Helper()
	winner := slices.Index(won, true)
	if winner < 0 || slices.Contains(won[winner+1:], true) {
		t.Fatalf("the takes answered %v, and exactly one of them wins", won)
	}
	return winner
}

// leaseSession creates a session of the profile and returns its id, which is also the id of its conversation
func leaseSession(t *testing.T, st *store, profile string) string {
	t.Helper()
	session, err := st.Create(t.Context(), &sessionsv1.Session{Profile: profile, Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	return session.GetId()
}

// expireRows moves the expiry of every row that holder has in the table to ago before now
func expireRows(t *testing.T, st *store, table, holder string, ago time.Duration) {
	t.Helper()
	fencedExec(t, st, `UPDATE `+table+` SET expires_at = ? WHERE holder = ?`, now()-ago.Seconds(), holder)
}

// haltWith makes every write of the store fail with err, as the store does once it finds its file replaced or damaged, and nil lets the
// store write again
func haltWith(st *store, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.halted = err
}

// lockTaken fails the test unless TryCompressionLock answers want without an error
func lockTaken(t *testing.T, c authority.Coordination, session, holder string, ttl time.Duration, want bool) {
	t.Helper()
	if got, err := c.TryCompressionLock(t.Context(), session, holder, ttl); err != nil || got != want {
		t.Fatalf("TryCompressionLock(%q, %q, %s) = %v, %v, want %v", session, holder, ttl, got, err, want)
	}
}

// lockRefreshed fails the test unless RefreshCompressionLock with the usual lifetime answers want without an error
func lockRefreshed(t *testing.T, c authority.Coordination, session, holder string, want bool) {
	t.Helper()
	if got, err := c.RefreshCompressionLock(t.Context(), session, holder, authority.CompressionLockTTL); err != nil || got != want {
		t.Fatalf("RefreshCompressionLock(%q, %q) = %v, %v, want %v", session, holder, got, err, want)
	}
}

// lockReleased fails the test when ReleaseCompressionLock fails
func lockReleased(t *testing.T, c authority.Coordination, session, holder string) {
	t.Helper()
	if err := c.ReleaseCompressionLock(t.Context(), session, holder); err != nil {
		t.Fatalf("ReleaseCompressionLock(%q, %q) = %v", session, holder, err)
	}
}

// lockHolderIs fails the test unless CompressionLockHolder answers want without an error
func lockHolderIs(t *testing.T, c authority.Coordination, session, want string) {
	t.Helper()
	if got, err := c.CompressionLockHolder(t.Context(), session); err != nil || got != want {
		t.Fatalf("CompressionLockHolder(%q) = %q, %v, want %q", session, got, err, want)
	}
}

// leaseTaken fails the test unless TryTurnLease with the store's usual patience answers want without an error
func leaseTaken(t *testing.T, c authority.Coordination, session, holder string, ttl time.Duration, want bool) {
	t.Helper()
	if got, err := c.TryTurnLease(t.Context(), session, holder, ttl, authority.StorePatience); err != nil || got != want {
		t.Fatalf("TryTurnLease(%q, %q, %s) = %v, %v, want %v", session, holder, ttl, got, err, want)
	}
}

// leaseRefreshed fails the test unless RefreshTurnLease with the store's usual patience answers want without an error
func leaseRefreshed(t *testing.T, c authority.Coordination, session, holder string, ttl time.Duration, want bool) {
	t.Helper()
	if got, err := c.RefreshTurnLease(t.Context(), session, holder, ttl, authority.StorePatience); err != nil || got != want {
		t.Fatalf("RefreshTurnLease(%q, %q, %s) = %v, %v, want %v", session, holder, ttl, got, err, want)
	}
}

// leaseReleased fails the test when ReleaseTurnLease fails
func leaseReleased(t *testing.T, c authority.Coordination, session, holder string) {
	t.Helper()
	if err := c.ReleaseTurnLease(t.Context(), session, holder); err != nil {
		t.Fatalf("ReleaseTurnLease(%q, %q) = %v", session, holder, err)
	}
}

// leaseExpiry returns what TurnLeaseExpiry answers, and fails the test when it fails
func leaseExpiry(t *testing.T, c authority.Coordination, session, holder string) time.Time {
	t.Helper()
	expires, err := c.TurnLeaseExpiry(t.Context(), session, holder)
	if err != nil {
		t.Fatalf("TurnLeaseExpiry(%q, %q) = %v", session, holder, err)
	}
	return expires
}

// The compression lock has one holder at a time: another holder is refused while the lock lives, its holder takes it again and keeps
// the expiry it had, a release by another holder leaves it, and its holder's release frees it, twice as well as once. The store with the
// lock declares the Claims capability
func TestCompressionLockHasOneHolder(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	if !st.Capabilities().Claims {
		t.Fatal("the store with compression locks and turn leases does not declare Claims")
	}
	c := st.Coordination()
	lockHolderIs(t, c, "s1", "")
	lockTaken(t, c, "s1", "holder-a", authority.CompressionLockTTL, true)
	expires := fencedText(t, st, `SELECT expires_at FROM compression_locks WHERE session_id = 's1'`)
	lockTaken(t, c, "s1", "holder-b", authority.CompressionLockTTL, false)
	lockTaken(t, c, "s1", "holder-a", time.Hour, true)
	if again := fencedText(t, st, `SELECT expires_at FROM compression_locks WHERE session_id = 's1'`); again != expires {
		t.Fatalf("taking its live lock again moved the expiry from %s to %s", expires, again)
	}
	lockHolderIs(t, c, "s1", "holder-a")
	lockTaken(t, c, "s2", "holder-b", authority.CompressionLockTTL, true)
	lockReleased(t, c, "s1", "holder-b")
	lockHolderIs(t, c, "s1", "holder-a")
	lockReleased(t, c, "s1", "holder-a")
	lockHolderIs(t, c, "s1", "")
	lockTaken(t, c, "s1", "holder-b", authority.CompressionLockTTL, true)
	lockReleased(t, c, "s1", "holder-b")
	lockReleased(t, c, "s1", "holder-b")
	lockHolderIs(t, c, "s1", "")
	lockHolderIs(t, c, "s2", "holder-b")
}

// A compression lock that expired reads as no holder, its holder revives it with a refresh while no one took it, another holder can
// neither refresh nor take the revived lock, and an expired lock is reclaimed by the next holder that takes it
func TestCompressionLockExpiryIsReclaimedAndRevivedByItsHolder(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	c := st.Coordination()
	lockTaken(t, c, "sx", "holder-a", -time.Second, true)
	lockHolderIs(t, c, "sx", "")
	lockRefreshed(t, c, "sx", "holder-a", true)
	lockHolderIs(t, c, "sx", "holder-a")
	lockRefreshed(t, c, "sx", "holder-b", false)
	lockTaken(t, c, "sx", "holder-c", authority.CompressionLockTTL, false)
	lockTaken(t, c, "sy", "holder-a", -time.Second, true)
	lockTaken(t, c, "sy", "holder-b", authority.CompressionLockTTL, true)
	lockHolderIs(t, c, "sy", "holder-b")
}

// An empty session takes, refreshes, releases and reads no lock and writes nothing, while an empty holder takes a lock like any other
// holder and can't refresh it
func TestCompressionLockEmptyArguments(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	c := st.Coordination()
	lockTaken(t, c, "", "holder-x", authority.CompressionLockTTL, false)
	lockRefreshed(t, c, "", "holder-x", false)
	lockReleased(t, c, "", "holder-x")
	lockHolderIs(t, c, "", "")
	if n := fencedText(t, st, `SELECT count(*) FROM compression_locks`); n != "0" {
		t.Fatalf("an empty session wrote %s locks", n)
	}
	lockTaken(t, c, "s1", "", authority.CompressionLockTTL, true)
	lockRefreshed(t, c, "s1", "", false)
	if n := fencedText(t, st, `SELECT count(*) FROM compression_locks WHERE session_id = 's1' AND holder = ''`); n != "1" {
		t.Fatalf("the lock of an empty holder is in %s rows, want 1", n)
	}
	lockTaken(t, c, "s1", "holder-x", authority.CompressionLockTTL, false)
}

// A compression lock write on a store that failed is logged and answers false or nothing, so the summary waits, while a store whose file
// was replaced returns its error from every lock write and still answers the holder read from the file it opened. A failed read returns
// its error and never reads as no holder, and a write whose context ended returns the end of the context
func TestCompressionLockFailures(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	c := st.Coordination()
	lockTaken(t, c, "s1", "h", authority.CompressionLockTTL, true)
	haltWith(st, sessions.Halted(&fault.StoreError{Kind: fault.ErrCorrupt}))
	if won, err := c.TryCompressionLock(ctx, "s2", "h", authority.CompressionLockTTL); won || err != nil {
		t.Fatalf("a take on a failed store answered %v, %v, want false and no error", won, err)
	}
	if refreshed, err := c.RefreshCompressionLock(ctx, "s1", "h", authority.CompressionLockTTL); refreshed || err != nil {
		t.Fatalf("a refresh on a failed store answered %v, %v, want false and no error", refreshed, err)
	}
	if err := c.ReleaseCompressionLock(ctx, "s1", "h"); err != nil {
		t.Fatalf("a release on a failed store answered %v, want no error", err)
	}
	lockHolderIs(t, c, "s1", "h")
	haltWith(st, replaced())
	if won, err := c.TryCompressionLock(ctx, "s1", "h", authority.CompressionLockTTL); won || !errors.Is(err, fault.ErrReplaced) {
		t.Fatalf("a take on a replaced store answered %v, %v, want the replaced store's error", won, err)
	}
	if refreshed, err := c.RefreshCompressionLock(ctx, "s1", "h", authority.CompressionLockTTL); refreshed ||
		!errors.Is(err, fault.ErrReplaced) {
		t.Fatalf("a refresh on a replaced store answered %v, %v, want the replaced store's error", refreshed, err)
	}
	if err := c.ReleaseCompressionLock(ctx, "s1", "h"); !errors.Is(err, fault.ErrReplaced) {
		t.Fatalf("a release on a replaced store answered %v, want the replaced store's error", err)
	}
	lockHolderIs(t, c, "s1", "h")
	haltWith(st, nil)
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if holder, err := c.CompressionLockHolder(ended, "s1"); err == nil {
		t.Fatalf("a failed read answered the holder %q and no error", holder)
	}
	if won, err := c.TryCompressionLock(ended, "s3", "h", authority.CompressionLockTTL); won || !errors.Is(err, context.Canceled) {
		t.Fatalf("a take whose context ended answered %v, %v, want the end of the context", won, err)
	}
	lockHolderIs(t, c, "s1", "h")
	lockHolderIs(t, c, "s3", "")
}

// Of six holders that take one compression lock at once, through two stores on one file as two processes would, exactly one wins, and
// both stores read that winner until its release
func TestCompressionLockOneWinnerAcrossGoroutines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, _ := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	ctx := t.Context()
	stores := []authority.Coordination{first.Coordination(), second.Coordination()}
	var takes []func() (bool, error)
	for i := range 6 {
		takes = append(takes, func() (bool, error) {
			return stores[i%2].TryCompressionLock(ctx, "storm", "racer-"+strconv.Itoa(i), authority.CompressionLockTTL)
		})
	}
	winner := "racer-" + strconv.Itoa(oneWinner(t, raced(t, takes...)))
	lockHolderIs(t, stores[0], "storm", winner)
	lockHolderIs(t, stores[1], "storm", winner)
	lockReleased(t, stores[1], "storm", winner)
	lockHolderIs(t, stores[0], "storm", "")
}

// A compression lock whose holder names a process that has ended is reclaimed before it expires, while the lock of another live process
// and a lock whose holder names no process wait for their expiry
func TestCompressionLockOfAnEndedProcessIsReclaimed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	other, _ := openTestStore(t, dir)
	gone := endedKey(t, dir)
	c := st.Coordination()
	mine := authority.LeaseHolder(st.self(), "compress")
	lockTaken(t, c, "s1", authority.LeaseHolder(gone, "compress"), authority.CompressionLockTTL, true)
	lockTaken(t, c, "s1", mine, authority.CompressionLockTTL, true)
	lockHolderIs(t, c, "s1", mine)
	lockTaken(t, c, "s2", authority.LeaseHolder(other.self(), "compress"), authority.CompressionLockTTL, true)
	lockTaken(t, c, "s2", mine, authority.CompressionLockTTL, false)
	lockTaken(t, c, "s3", "unstructured", authority.CompressionLockTTL, true)
	lockTaken(t, c, "s3", mine, authority.CompressionLockTTL, false)
	expireRows(t, st, "compression_locks", "unstructured", time.Second)
	lockTaken(t, c, "s3", mine, authority.CompressionLockTTL, true)
}

// Of six holders that take the turn lease of one session at once, through two stores on one file, exactly one wins: the winner refreshes
// the lease and the refresh of every other holder is refused
func TestTurnLeaseOneWinnerAcrossGoroutines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, _ := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	ctx := t.Context()
	root := leaseSession(t, first, "default")
	stores := []authority.Coordination{first.Coordination(), second.Coordination()}
	var takes []func() (bool, error)
	for i := range 6 {
		takes = append(takes, func() (bool, error) {
			return stores[i%2].TryTurnLease(ctx, root, "contender-"+strconv.Itoa(i), authority.TurnLeaseTTL, authority.StorePatience)
		})
	}
	won := raced(t, takes...)
	oneWinner(t, won)
	for i, winner := range won {
		leaseRefreshed(t, stores[(i+1)%2], root, "contender-"+strconv.Itoa(i), authority.TurnLeaseTTL, winner)
	}
}

// A lease lasts its ttl from the take, a holder that takes its live lease again keeps the expiry it had, and a lease that expired is
// taken by the next holder
func TestTurnLeaseRetakeKeepsItsExpiry(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	c := st.Coordination()
	start := time.Now()
	leaseTaken(t, c, "lease-root", "holder-a", 2*time.Second, true)
	expires := leaseExpiry(t, c, "lease-root", "holder-a")
	if expires.Before(start.Add(2*time.Second-time.Millisecond)) || expires.After(time.Now().Add(2*time.Second+time.Millisecond)) {
		t.Fatalf("a lease of 2s taken at %s expires at %s", start, expires)
	}
	leaseTaken(t, c, "lease-root", "holder-a", time.Hour, true)
	if again := leaseExpiry(t, c, "lease-root", "holder-a"); !again.Equal(expires) {
		t.Fatalf("taking its live lease again moved the expiry from %s to %s", expires, again)
	}
	leaseTaken(t, c, "lease-root", "holder-b", authority.TurnLeaseTTL, false)
	expireRows(t, st, "session_turn_leases", "holder-a", 0)
	leaseTaken(t, c, "lease-root", "holder-b", authority.TurnLeaseTTL, true)
}

// TurnLeaseExpiry reads the committed expiry of the holder's own lease, a ttl below the least is raised to authority.TurnLeaseMinTTL, and
// another holder and empty arguments read the zero time
func TestTurnLeaseExpiryReadsOnlyTheHoldersLease(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	c := st.Coordination()
	before := time.Now()
	leaseTaken(t, c, "lease-root", "holder-a", 0, true)
	if expires := leaseExpiry(t, c, "lease-root", "holder-a"); expires.Before(before.Add(authority.TurnLeaseMinTTL - time.Millisecond)) {
		t.Fatalf("a lease with no ttl taken at %s expires at %s, earlier than its least lifetime", before, expires)
	}
	for _, read := range [][2]string{{"lease-root", "holder-b"}, {"", "holder-a"}, {"lease-root", ""}} {
		if expires := leaseExpiry(t, c, read[0], read[1]); !expires.IsZero() {
			t.Fatalf("TurnLeaseExpiry(%q, %q) = %s, want the zero time", read[0], read[1], expires)
		}
	}
}

// A refresh sets the expiry to its ttl from a moment no earlier than the call, a lease that expired is revived by its holder's refresh
// while no one took it, and once another holder took it the refresh of the holder before is refused
func TestTurnLeaseRefreshRevivesItsLeaseUntilAnotherTakesIt(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	c := st.Coordination()
	leaseTaken(t, c, "lease-root", "holder-a", 2*time.Second, true)
	before := time.Now()
	leaseRefreshed(t, c, "lease-root", "holder-a", time.Hour, true)
	if expires := leaseExpiry(t, c, "lease-root", "holder-a"); expires.Before(before.Add(time.Hour - time.Millisecond)) {
		t.Fatalf("a refresh of an hour called at %s set the expiry %s", before, expires)
	}
	leaseTaken(t, c, "lease-root", "holder-b", authority.TurnLeaseTTL, false)
	leaseTaken(t, c, "slow-root", "slow-turn", authority.TurnLeaseTTL, true)
	expireRows(t, st, "session_turn_leases", "slow-turn", time.Second)
	leaseRefreshed(t, c, "slow-root", "slow-turn", authority.TurnLeaseTTL, true)
	leaseTaken(t, c, "slow-root", "contender", authority.TurnLeaseTTL, false)
	leaseTaken(t, c, "late-root", "late-turn", authority.TurnLeaseTTL, true)
	expireRows(t, st, "session_turn_leases", "late-turn", time.Second)
	leaseTaken(t, c, "late-root", "contender", authority.TurnLeaseTTL, true)
	leaseRefreshed(t, c, "late-root", "late-turn", authority.TurnLeaseTTL, false)
	leaseRefreshed(t, c, "late-root", "contender", authority.TurnLeaseTTL, true)
}

// A release by another holder leaves the lease, its holder's release frees it and may run twice, its holder releases its expired lease
// so a late refresh can't revive it, and empty arguments take, refresh and release nothing and write nothing
func TestTurnLeaseReleaseIsHolderQualified(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	c := st.Coordination()
	leaseTaken(t, c, "lease-root", "holder-a", authority.TurnLeaseTTL, true)
	leaseReleased(t, c, "lease-root", "holder-b")
	leaseRefreshed(t, c, "lease-root", "holder-a", authority.TurnLeaseTTL, true)
	leaseTaken(t, c, "lease-root", "holder-b", authority.TurnLeaseTTL, false)
	leaseReleased(t, c, "lease-root", "holder-a")
	leaseRefreshed(t, c, "lease-root", "holder-a", authority.TurnLeaseTTL, false)
	leaseReleased(t, c, "lease-root", "holder-a")
	leaseReleased(t, c, "lease-other", "nobody")
	leaseTaken(t, c, "lease-root", "holder-b", authority.TurnLeaseTTL, true)
	leaseTaken(t, c, "slow-root", "slow-turn", authority.TurnLeaseTTL, true)
	expireRows(t, st, "session_turn_leases", "slow-turn", time.Second)
	leaseReleased(t, c, "slow-root", "slow-turn")
	leaseRefreshed(t, c, "slow-root", "slow-turn", authority.TurnLeaseTTL, false)
	leaseTaken(t, c, "", "holder-b", authority.TurnLeaseTTL, false)
	leaseTaken(t, c, "lease-empty", "", authority.TurnLeaseTTL, false)
	leaseRefreshed(t, c, "", "holder-b", authority.TurnLeaseTTL, false)
	leaseRefreshed(t, c, "lease-root", "", authority.TurnLeaseTTL, false)
	leaseReleased(t, c, "", "holder-b")
	leaseReleased(t, c, "lease-root", "")
	if n := fencedText(t, st, `SELECT count(*) FROM session_turn_leases WHERE conversation_id IN ('', 'lease-empty') OR holder = ''`); n != "0" {
		t.Fatalf("empty arguments wrote %s leases", n)
	}
	leaseRefreshed(t, c, "lease-root", "holder-b", authority.TurnLeaseTTL, true)
}

// A lease whose holder names a process that has ended is taken over before it expires. A live process keeps its lease from the holder
// of an ended process and from the holder of another live process, and a holder that names no process keeps its lease until it expires
func TestTurnLeaseOfAnEndedProcessIsTakenOverBeforeItExpires(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	other, _ := openTestStore(t, dir)
	gone := endedKey(t, dir)
	c := st.Coordination()
	live := authority.LeaseHolder(st.self(), "t2")
	leaseTaken(t, c, "lease-root", authority.LeaseHolder(gone, "t1"), authority.TurnLeaseTTL, true)
	leaseTaken(t, c, "lease-root", live, authority.TurnLeaseTTL, true)
	leaseTaken(t, c, "lease-root", authority.LeaseHolder(gone, "t3"), authority.TurnLeaseTTL, false)
	leaseTaken(t, c, "lease-root", authority.LeaseHolder(other.self(), "t3"), authority.TurnLeaseTTL, false)
	leaseRefreshed(t, c, "lease-root", live, authority.TurnLeaseTTL, true)
	leaseTaken(t, c, "lease-third", authority.LeaseHolder(other.self(), "t4"), authority.TurnLeaseTTL, true)
	leaseTaken(t, c, "lease-third", live, authority.TurnLeaseTTL, false)
	leaseTaken(t, c, "lease-other", "unstructured", authority.TurnLeaseTTL, true)
	leaseTaken(t, c, "lease-other", authority.LeaseHolder(gone, "t5"), authority.TurnLeaseTTL, false)
	leaseTaken(t, c, "lease-other", live, authority.TurnLeaseTTL, false)
	expireRows(t, st, "session_turn_leases", "unstructured", 0)
	leaseTaken(t, c, "lease-other", live, authority.TurnLeaseTTL, true)
}

// Every take first deletes the leases that expired more than authority.TurnLeaseSweepGrace ago, so their late refresh fails, while a
// lease that expired lately stays for its holder's refresh
func TestTurnLeaseTakeSweepsLeasesExpiredLongAgo(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	c := st.Coordination()
	leaseTaken(t, c, "lease-ancient", "ancient", authority.TurnLeaseTTL, true)
	leaseTaken(t, c, "lease-recent", "recent", authority.TurnLeaseTTL, true)
	expireRows(t, st, "session_turn_leases", "ancient", authority.TurnLeaseSweepGrace+2*time.Second)
	expireRows(t, st, "session_turn_leases", "recent", authority.TurnLeaseSweepGrace-time.Minute)
	leaseTaken(t, c, "lease-root", "sweeper", authority.TurnLeaseTTL, true)
	leaseRefreshed(t, c, "lease-ancient", "ancient", authority.TurnLeaseTTL, false)
	leaseRefreshed(t, c, "lease-recent", "recent", authority.TurnLeaseTTL, true)
}

// The lease is keyed on the conversation: the continuation a compression made shares the lease of the session it continued, while a
// branch, a subagent and a session that does not exist each have a lease of their own
func TestTurnLeaseIsKeyedOnTheConversation(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	c := st.Coordination()
	root := leaseSession(t, st, "default")
	if err := st.Own(ctx, root); err != nil {
		t.Fatal(err)
	}
	revision, err := strconv.ParseInt(fencedText(t, st, `SELECT transcript_revision FROM sessions WHERE id = ?`, root), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	continued, err := st.Continue(ctx, root, revision, &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")})
	if err != nil {
		t.Fatal(err)
	}
	child := continued.GetId()
	leaseTaken(t, c, child, "segment-holder", authority.TurnLeaseTTL, true)
	leaseTaken(t, c, root, "root-holder", authority.TurnLeaseTTL, false)
	leaseRefreshed(t, c, root, "segment-holder", authority.TurnLeaseTTL, true)
	if expires := leaseExpiry(t, c, root, "segment-holder"); expires.IsZero() {
		t.Fatal("the lease taken through the continuation is not read through the session it continued")
	}
	branched, err := st.Branch(ctx, &sessionsv1.BranchRequest{Id: root, Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	leaseTaken(t, c, branched.GetId(), "branch-holder", authority.TurnLeaseTTL, true)
	subagent, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", ParentId: root, Relation: sessions.RelationSubagent})
	if err != nil {
		t.Fatal(err)
	}
	leaseTaken(t, c, subagent.GetId(), "subagent-holder", authority.TurnLeaseTTL, true)
	leaseTaken(t, c, "never-created", "ghost", authority.TurnLeaseTTL, true)
	leaseReleased(t, c, root, "segment-holder")
	leaseTaken(t, c, child, "root-holder", authority.TurnLeaseTTL, true)
	if n := fencedText(t, st, `SELECT count(*) FROM session_turn_leases WHERE conversation_id = ? AND holder = 'root-holder'`, root); n != "1" {
		t.Fatalf("the lease taken through the continuation is kept under %s rows of the conversation, want 1", n)
	}
}

// One take whose patience is half a second, behind a writer that another connection holds, gives up with the store's contention error
// within that patience and not after the store's usual write patience, so AcquireTurnLease keeps its deadline
func TestTurnLeaseTakeBehindAHeldWriterGivesUpWithinItsPatience(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	c := st.Coordination()
	leaseExpiry(t, c, "lease-root", "waiter")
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
	started := time.Now()
	won, err := c.TryTurnLease(ctx, "lease-root", "waiter", 30*time.Second, 500*time.Millisecond)
	waited := time.Since(started)
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	if won || !errors.Is(err, fault.ErrContention) {
		t.Fatalf("a take behind a held writer answered %v, %v, want the contention error", won, err)
	}
	if waited >= 5*time.Second {
		t.Fatalf("a take with half a second of patience waited %s for the writer", waited)
	}
	leaseTaken(t, c, "lease-root", "waiter", authority.TurnLeaseTTL, true)
}

// The turn lease writes and reads return a failure of the store, and ActiveTurnLeases logs a failed read and reports no conversation
func TestTurnLeaseVerbsReturnStoreFailures(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	c := st.Coordination()
	leaseTaken(t, c, "lease-root", "holder-a", authority.TurnLeaseTTL, true)
	haltWith(st, sessions.Halted(&fault.StoreError{Kind: fault.ErrCorrupt}))
	if won, err := c.TryTurnLease(ctx, "lease-other", "holder-a", authority.TurnLeaseTTL, authority.StorePatience); won ||
		!errors.Is(err, fault.ErrCorrupt) {
		t.Fatalf("a take on a failed store answered %v, %v, want its failure", won, err)
	}
	if refreshed, err := c.RefreshTurnLease(ctx, "lease-root", "holder-a", authority.TurnLeaseTTL, 0); refreshed ||
		!errors.Is(err, fault.ErrCorrupt) {
		t.Fatalf("a refresh on a failed store answered %v, %v, want its failure", refreshed, err)
	}
	if err := c.ReleaseTurnLease(ctx, "lease-root", "holder-a"); !errors.Is(err, fault.ErrCorrupt) {
		t.Fatalf("a release on a failed store answered %v, want its failure", err)
	}
	haltWith(st, nil)
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if expires, err := c.TurnLeaseExpiry(ended, "lease-root", "holder-a"); err == nil {
		t.Fatalf("a failed read answered the expiry %s and no error", expires)
	}
	if active := c.ActiveTurnLeases(ended, ""); active != nil {
		t.Fatalf("a failed read reported the active leases %v", active)
	}
	if active := c.ActiveTurnLeases(ctx, ""); !slices.Equal(active, []string{"lease-root"}) {
		t.Fatalf("the active leases are %v after the failures, want the lease taken before them", active)
	}
}

// ActiveTurnLeases reports the conversations whose lease has not expired and whose holder's process runs, of every profile or of one
// profile, and a released lease leaves the report
func TestActiveTurnLeasesAreLiveUnexpiredAndOfTheProfile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	gone := endedKey(t, dir)
	c := st.Coordination()
	reported := func(profile string, want ...string) {
		t.Helper()
		slices.Sort(want)
		if got := c.ActiveTurnLeases(t.Context(), profile); !slices.Equal(got, want) {
			t.Fatalf("ActiveTurnLeases(%q) = %v, want %v", profile, got, want)
		}
	}
	reported("")
	live := authority.LeaseHolder(st.self(), "turn")
	mine, theirs, lapsed := leaseSession(t, st, "default"), leaseSession(t, st, "default"), leaseSession(t, st, "default")
	work := leaseSession(t, st, "work")
	leaseTaken(t, c, mine, live, authority.TurnLeaseTTL, true)
	leaseTaken(t, c, theirs, authority.LeaseHolder(gone, "turn"), authority.TurnLeaseTTL, true)
	leaseTaken(t, c, work, live, authority.TurnLeaseTTL, true)
	leaseTaken(t, c, lapsed, "lapsed-turn", authority.TurnLeaseTTL, true)
	expireRows(t, st, "session_turn_leases", "lapsed-turn", time.Second)
	reported("default", mine)
	reported("work", work)
	reported("", mine, work)
	reported("nobody")
	leaseReleased(t, c, mine, live)
	reported("default")
	reported("", work)
}

// AcquireTurnLease over the store makes one take for a wait of zero, and otherwise waits for the lease that another store on the file
// holds and takes it once that store released it
func TestAcquireTurnLeaseWaitsForTheHolder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, _ := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	ctx := t.Context()
	holding, waiting := first.Coordination(), second.Coordination()
	root := leaseSession(t, first, "default")
	leaseTaken(t, holding, root, "first-turn", authority.TurnLeaseTTL, true)
	once := authority.LeaseWait{TTL: authority.TurnLeaseTTL, Patience: authority.StorePatience}
	if won, err := authority.AcquireTurnLease(ctx, waiting, root, "second-turn", once); won || err != nil {
		t.Fatalf("one take of a held lease answered %v, %v, want false", won, err)
	}
	waits := 0
	wait := authority.LeaseWait{
		TTL:      authority.TurnLeaseTTL,
		Wait:     time.Minute,
		Poll:     10 * time.Millisecond,
		Patience: authority.StorePatience,
		// The first miss tells the holder to let go, so the next take finds the lease free
		OnWait: func(time.Duration) {
			waits++
			if waits == 1 {
				if err := holding.ReleaseTurnLease(ctx, root, "first-turn"); err != nil {
					t.Errorf("the release during the wait failed: %v", err)
				}
			}
		},
	}
	if won, err := authority.AcquireTurnLease(ctx, waiting, root, "second-turn", wait); !won || err != nil || waits == 0 {
		t.Fatalf("the wait for the lease answered %v, %v after %d notices, want the lease after the release", won, err, waits)
	}
	leaseRefreshed(t, holding, root, "second-turn", authority.TurnLeaseTTL, true)
	leaseTaken(t, holding, root, "first-turn", authority.TurnLeaseTTL, false)
}

// A cleanup streak counts each failed cleanup of its chat, a reset forgets it and may run twice, an empty key answers 1 and writes
// nothing, and a count after a read goes on from the streak read, which a reset then takes out of the streaks read next
func TestHygieneStreaksCountAndReset(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	c := st.Coordination()
	counted := func(key string, want int) {
		t.Helper()
		if got, err := c.IncrementHygiene(ctx, key); err != nil || got != want {
			t.Fatalf("IncrementHygiene(%q) = %d, %v, want %d", key, got, err, want)
		}
	}
	reset := func(key string) {
		t.Helper()
		if err := c.ResetHygiene(ctx, key); err != nil {
			t.Fatalf("ResetHygiene(%q) = %v", key, err)
		}
	}
	for want := 1; want <= 3; want++ {
		counted("agent:main:k1", want)
	}
	counted("agent:main:k2", 1)
	reset("agent:main:k1")
	reset("agent:main:k1")
	counted("agent:main:k1", 1)
	counted("agent:main:k2", 2)
	counted("", 1)
	counted("", 1)
	reset("")
	reset("agent:main:never")
	if n := fencedText(t, st, `SELECT count(*) FROM gateway_hygiene_state WHERE session_key = ''`); n != "0" {
		t.Fatalf("an empty key wrote %s streaks", n)
	}
	streaks, err := c.HygieneStreaks(ctx, sessions.ChatNamespace("default"))
	if want := map[string]int{"agent:main:k1": 1, "agent:main:k2": 2}; err != nil || !maps.Equal(streaks, want) {
		t.Fatalf("HygieneStreaks = %v, %v, want %v", streaks, err, want)
	}
	counted("agent:main:k2", 3)
	reset("agent:main:k2")
	counted("", 1)
	streaks, err = c.HygieneStreaks(ctx, sessions.ChatNamespace("default"))
	if want := map[string]int{"agent:main:k1": 1}; err != nil || !maps.Equal(streaks, want) {
		t.Fatalf("HygieneStreaks after the reset = %v, %v, want %v", streaks, err, want)
	}
}

// Two counts of one streak at once, through two stores on one file, read two consecutive values, and the next count reads the one after
func TestHygieneIncrementersReadConsecutiveValues(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, _ := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	ctx := t.Context()
	seen := raced(t,
		func() (int, error) { return first.Coordination().IncrementHygiene(ctx, "agent:main:race") },
		func() (int, error) { return second.Coordination().IncrementHygiene(ctx, "agent:main:race") })
	slices.Sort(seen)
	if !slices.Equal(seen, []int{1, 2}) {
		t.Fatalf("two counts at once read %v, want 1 and 2", seen)
	}
	if streak, err := first.Coordination().IncrementHygiene(ctx, "agent:main:race"); err != nil || streak != 3 {
		t.Fatalf("the next count read %d, %v, want 3", streak, err)
	}
}

// The streaks of a namespace are the keys that start with it, counted in characters, so a profile with letters outside ASCII reads its
// own chats and no chat of a profile whose name only starts like it
func TestHygieneStreaksMatchTheirNamespaceByCharacters(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	c := st.Coordination()
	keys := []string{"agent:café:chat", "agent:café:other", "agent:cafe:chat", "agent:caféx:chat"}
	for _, key := range keys {
		if _, err := c.IncrementHygiene(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	streaks, err := c.HygieneStreaks(ctx, sessions.ChatNamespace("café"))
	if want := map[string]int{"agent:café:chat": 1, "agent:café:other": 1}; err != nil || !maps.Equal(streaks, want) {
		t.Fatalf("HygieneStreaks of the profile café = %v, %v, want %v", streaks, err, want)
	}
	streaks, err = c.HygieneStreaks(ctx, "")
	if err != nil || len(streaks) != len(keys) {
		t.Fatalf("HygieneStreaks of every namespace = %v, %v, want all %d keys", streaks, err, len(keys))
	}
}

// A compression lock still names its holder at the instant it expires and is taken by another holder only a moment past it, while a turn
// lease is taken by another holder from the instant it expires (upstream test_contender_reclaims_only_strictly_after_expiry and
// test_holder_is_visible_at_exact_expiry). A take of the lock and the holder read judge by the same rule
func TestLeaseExpiryInstants(t *testing.T) {
	t.Parallel()
	const at = 2000.125
	for _, instant := range []struct {
		name        string
		until       float64
		lock, lease bool
	}{
		{"a moment before the expiry", at + 0.001, false, false},
		{"the instant of the expiry", at, false, true},
		{"a moment past the expiry", at - 0.001, true, true},
	} {
		if got := lockExpired(instant.until, at); got != instant.lock {
			t.Errorf("a compression lock at %s: expired is %v, want %v", instant.name, got, instant.lock)
		}
		if got := leaseExpired(instant.until, at); got != instant.lease {
			t.Errorf("a turn lease at %s: expired is %v, want %v", instant.name, got, instant.lease)
		}
	}
	st, _ := openTestStore(t, t.TempDir())
	c := st.Coordination()
	lockTaken(t, c, "s-ahead", "holder-a", time.Hour, true)
	lockHolderIs(t, c, "s-ahead", "holder-a")
	expireRows(t, st, "compression_locks", "holder-a", time.Millisecond)
	lockHolderIs(t, c, "s-ahead", "")
	lockTaken(t, c, "s-ahead", "holder-b", authority.CompressionLockTTL, true)
}

// A compression lock write made while the caller holds a memory lock returns the refusal of that memory lock, because it is a fault of
// the caller and no failure of the store to log and read as false, and it writes nothing; the same writes after the unlock go through
func TestCompressionLockUnderAMemoryLockReturnsItsRefusal(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	c := st.Coordination()
	lockTaken(t, c, "s1", "holder-a", authority.CompressionLockTTL, true)
	held := memlock.New("coordination-audit")
	held.Lock()
	won, takeErr := c.TryCompressionLock(ctx, "s2", "holder-a", authority.CompressionLockTTL)
	refreshed, refreshErr := c.RefreshCompressionLock(ctx, "s1", "holder-a", authority.CompressionLockTTL)
	releaseErr := c.ReleaseCompressionLock(ctx, "s1", "holder-a")
	held.Unlock()
	if won || refreshed {
		t.Fatalf("writes under a memory lock answered take %v and refresh %v, want false", won, refreshed)
	}
	for name, err := range map[string]error{"take": takeErr, "refresh": refreshErr, "release": releaseErr} {
		if under, ok := errors.AsType[*memlock.UnderLock](err); !ok || under.Operation != "write" || len(under.Sections) == 0 {
			t.Fatalf("the %s under a memory lock answered %v, want the refusal of the memory lock", name, err)
		}
	}
	lockHolderIs(t, c, "s1", "holder-a")
	lockHolderIs(t, c, "s2", "")
	lockReleased(t, c, "s1", "holder-a")
	lockTaken(t, c, "s2", "holder-a", authority.CompressionLockTTL, true)
}

// A compression lock of this process, of a holder whose process key does not parse and of a holder that names no process waits for its
// expiry, while the lock of a process that has ended is taken over and its former holder can neither refresh nor release the lock of the
// holder that took it, and neither can a holder whose lock lapsed and was taken (upstream test_lock_keeps_holders_not_provably_dead,
// test_lock_reclaims_a_provably_dead_holder_before_expiry and test_refresh_cannot_resurrect_a_lock_already_reclaimed)
func TestCompressionLockKeepsHoldersNotProvablyGone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, _ := openTestStore(t, dir)
	gone := endedKey(t, dir)
	c := st.Coordination()
	kept := []string{authority.LeaseHolder(st.self(), "own"), "99999999999999999999-1-deadbeef-0-0123456789abcdef:owner", "unstructured"}
	for i, holder := range kept {
		session := "kept-" + strconv.Itoa(i)
		lockTaken(t, c, session, holder, authority.CompressionLockTTL, true)
		lockTaken(t, c, session, "contender", authority.CompressionLockTTL, false)
		lockHolderIs(t, c, session, holder)
	}
	dead := authority.LeaseHolder(gone, "owner")
	lockTaken(t, c, "reclaimed", dead, authority.CompressionLockTTL, true)
	lockTaken(t, c, "reclaimed", "new", authority.CompressionLockTTL, true)
	lockRefreshed(t, c, "reclaimed", dead, false)
	lockReleased(t, c, "reclaimed", dead)
	lockHolderIs(t, c, "reclaimed", "new")
	lockTaken(t, c, "lapsed", "holder-a", -time.Second, true)
	lockTaken(t, c, "lapsed", "holder-b", authority.CompressionLockTTL, true)
	lockRefreshed(t, c, "lapsed", "holder-a", false)
	lockHolderIs(t, c, "lapsed", "holder-b")
}
