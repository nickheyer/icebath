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

	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// endedKey registers a temporary process in dir and immediately exits it so its key resolves as dead.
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

// raced invokes calls concurrently from a synchronized start barrier and returns their results in order.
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

// oneWinner returns the index of the single true element in won, failing if zero or multiple won.
func oneWinner(t *testing.T, won []bool) int {
	t.Helper()
	winner := slices.Index(won, true)
	if winner < 0 || slices.Contains(won[winner+1:], true) {
		t.Fatalf("expected exactly one winner, got %v", won)
	}
	return winner
}

// leaseSession creates a session under profile and returns its ID.
func leaseSession(t *testing.T, st *store, profile string) string {
	t.Helper()
	session, err := st.Create(t.Context(), &sessionsv1.Session{Profile: profile, Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	return session.GetId()
}

// expireRows shifts the expiry of holder's rows in table to ago before now.
func expireRows(t *testing.T, st *store, table, holder string, ago time.Duration) {
	t.Helper()
	fencedExec(t, st, `UPDATE `+table+` SET expires_at = ? WHERE holder = ?`, now()-ago.Seconds(), holder)
}

// haltWith injects err for store writes (simulating a replaced or corrupt file), or clears it when nil.
func haltWith(st *store, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.halted = err
}

func lockTaken(t *testing.T, c authority.Coordination, session, holder string, ttl time.Duration, want bool) {
	t.Helper()
	if got, err := c.TryCompressionLock(t.Context(), session, holder, ttl); err != nil || got != want {
		t.Fatalf("TryCompressionLock(%q, %q, %s) = %v, %v, want %v", session, holder, ttl, got, err, want)
	}
}

func lockRefreshed(t *testing.T, c authority.Coordination, session, holder string, want bool) {
	t.Helper()
	if got, err := c.RefreshCompressionLock(t.Context(), session, holder, authority.CompressionLockTTL); err != nil || got != want {
		t.Fatalf("RefreshCompressionLock(%q, %q) = %v, %v, want %v", session, holder, got, err, want)
	}
}

func lockReleased(t *testing.T, c authority.Coordination, session, holder string) {
	t.Helper()
	if err := c.ReleaseCompressionLock(t.Context(), session, holder); err != nil {
		t.Fatalf("ReleaseCompressionLock(%q, %q) = %v", session, holder, err)
	}
}

func lockHolderIs(t *testing.T, c authority.Coordination, session, want string) {
	t.Helper()
	if got, err := c.CompressionLockHolder(t.Context(), session); err != nil || got != want {
		t.Fatalf("CompressionLockHolder(%q) = %q, %v, want %q", session, got, err, want)
	}
}

func leaseTaken(t *testing.T, c authority.Coordination, session, holder string, ttl time.Duration, want bool) {
	t.Helper()
	if got, err := c.TryTurnLease(t.Context(), session, holder, ttl, authority.StorePatience); err != nil || got != want {
		t.Fatalf("TryTurnLease(%q, %q, %s) = %v, %v, want %v", session, holder, ttl, got, err, want)
	}
}

func leaseRefreshed(t *testing.T, c authority.Coordination, session, holder string, ttl time.Duration, want bool) {
	t.Helper()
	if got, err := c.RefreshTurnLease(t.Context(), session, holder, ttl, authority.StorePatience); err != nil || got != want {
		t.Fatalf("RefreshTurnLease(%q, %q, %s) = %v, %v, want %v", session, holder, ttl, got, err, want)
	}
}

func leaseReleased(t *testing.T, c authority.Coordination, session, holder string) {
	t.Helper()
	if err := c.ReleaseTurnLease(t.Context(), session, holder); err != nil {
		t.Fatalf("ReleaseTurnLease(%q, %q) = %v", session, holder, err)
	}
}

func leaseExpiry(t *testing.T, c authority.Coordination, session, holder string) time.Time {
	t.Helper()
	expires, err := c.TurnLeaseExpiry(t.Context(), session, holder)
	if err != nil {
		t.Fatalf("TurnLeaseExpiry(%q, %q) = %v", session, holder, err)
	}
	return expires
}

func TestCompressionLockHasOneHolder(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	if !st.Capabilities().Claims {
		t.Fatal("store does not declare Claims capability")
	}
	c := st.Coordination()
	lockHolderIs(t, c, "s1", "")
	lockTaken(t, c, "s1", "holder-a", authority.CompressionLockTTL, true)
	expires := fencedText(t, st, `SELECT expires_at FROM compression_locks WHERE session_id = 's1'`)
	lockTaken(t, c, "s1", "holder-b", authority.CompressionLockTTL, false)
	lockTaken(t, c, "s1", "holder-a", time.Hour, true)
	if again := fencedText(t, st, `SELECT expires_at FROM compression_locks WHERE session_id = 's1'`); again != expires {
		t.Fatalf("re-acquiring live lock changed expiry from %s to %s", expires, again)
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

func TestCompressionLockEmptyArguments(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	c := st.Coordination()
	lockTaken(t, c, "", "holder-x", authority.CompressionLockTTL, false)
	lockRefreshed(t, c, "", "holder-x", false)
	lockReleased(t, c, "", "holder-x")
	lockHolderIs(t, c, "", "")
	if n := fencedText(t, st, `SELECT count(*) FROM compression_locks`); n != "0" {
		t.Fatalf("empty session wrote %s locks", n)
	}
	lockTaken(t, c, "s1", "", authority.CompressionLockTTL, true)
	lockRefreshed(t, c, "s1", "", false)
	if n := fencedText(t, st, `SELECT count(*) FROM compression_locks WHERE session_id = 's1' AND holder = ''`); n != "1" {
		t.Fatalf("empty-holder lock row count = %s, want 1", n)
	}
	lockTaken(t, c, "s1", "holder-x", authority.CompressionLockTTL, false)
}

// TestCompressionLockFailures verifies store failure, replaced-store, and canceled-context handling for compression lock operations.
func TestCompressionLockFailures(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	c := st.Coordination()
	lockTaken(t, c, "s1", "h", authority.CompressionLockTTL, true)
	haltWith(st, sessions.Halted(&fault.StoreError{Kind: fault.ErrCorrupt}))
	if won, err := c.TryCompressionLock(ctx, "s2", "h", authority.CompressionLockTTL); won || err != nil {
		t.Fatalf("TryCompressionLock on failed store = %v, %v, want false, nil", won, err)
	}
	if refreshed, err := c.RefreshCompressionLock(ctx, "s1", "h", authority.CompressionLockTTL); refreshed || err != nil {
		t.Fatalf("RefreshCompressionLock on failed store = %v, %v, want false, nil", refreshed, err)
	}
	if err := c.ReleaseCompressionLock(ctx, "s1", "h"); err != nil {
		t.Fatalf("ReleaseCompressionLock on failed store = %v, want nil", err)
	}
	lockHolderIs(t, c, "s1", "h")
	haltWith(st, replaced())
	if won, err := c.TryCompressionLock(ctx, "s1", "h", authority.CompressionLockTTL); won || !errors.Is(err, fault.ErrReplaced) {
		t.Fatalf("TryCompressionLock on replaced store = %v, %v, want fault.ErrReplaced", won, err)
	}
	if refreshed, err := c.RefreshCompressionLock(ctx, "s1", "h", authority.CompressionLockTTL); refreshed ||
		!errors.Is(err, fault.ErrReplaced) {
		t.Fatalf("RefreshCompressionLock on replaced store = %v, %v, want fault.ErrReplaced", refreshed, err)
	}
	if err := c.ReleaseCompressionLock(ctx, "s1", "h"); !errors.Is(err, fault.ErrReplaced) {
		t.Fatalf("ReleaseCompressionLock on replaced store = %v, want fault.ErrReplaced", err)
	}
	lockHolderIs(t, c, "s1", "h")
	haltWith(st, nil)
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if holder, err := c.CompressionLockHolder(ended, "s1"); err == nil {
		t.Fatalf("CompressionLockHolder on canceled context = %q, nil, want error", holder)
	}
	if won, err := c.TryCompressionLock(ended, "s3", "h", authority.CompressionLockTTL); won || !errors.Is(err, context.Canceled) {
		t.Fatalf("TryCompressionLock on canceled context = %v, %v, want context.Canceled", won, err)
	}
	lockHolderIs(t, c, "s1", "h")
	lockHolderIs(t, c, "s3", "")
}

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

// TestCompressionLockOfAnEndedProcessIsReclaimed verifies dead-process lock reclamation while keeping live and unstructured holders.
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

func TestTurnLeaseRetakeKeepsItsExpiry(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	c := st.Coordination()
	// The lease outlasts the test however slowly it runs, so the retake and the contender both find it live.
	const ttl = 30 * time.Minute
	start := time.Now()
	leaseTaken(t, c, "lease-root", "holder-a", ttl, true)
	expires := leaseExpiry(t, c, "lease-root", "holder-a")
	if expires.Before(start.Add(ttl-time.Millisecond)) || expires.After(time.Now().Add(ttl+time.Millisecond)) {
		t.Fatalf("%s lease taken at %s expires at %s", ttl, start, expires)
	}
	leaseTaken(t, c, "lease-root", "holder-a", time.Hour, true)
	if again := leaseExpiry(t, c, "lease-root", "holder-a"); !again.Equal(expires) {
		t.Fatalf("re-acquiring live lease changed expiry from %s to %s", expires, again)
	}
	leaseTaken(t, c, "lease-root", "holder-b", authority.TurnLeaseTTL, false)
	expireRows(t, st, "session_turn_leases", "holder-a", 0)
	leaseTaken(t, c, "lease-root", "holder-b", authority.TurnLeaseTTL, true)
}

func TestTurnLeaseExpiryReadsOnlyTheHoldersLease(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	c := st.Coordination()
	before := time.Now()
	leaseTaken(t, c, "lease-root", "holder-a", 0, true)
	if expires := leaseExpiry(t, c, "lease-root", "holder-a"); expires.Before(before.Add(authority.TurnLeaseMinTTL - time.Millisecond)) {
		t.Fatalf("zero-TTL lease taken at %s expires at %s, before minimum TTL", before, expires)
	}
	for _, read := range [][2]string{{"lease-root", "holder-b"}, {"", "holder-a"}, {"lease-root", ""}} {
		if expires := leaseExpiry(t, c, read[0], read[1]); !expires.IsZero() {
			t.Fatalf("TurnLeaseExpiry(%q, %q) = %s, want zero time", read[0], read[1], expires)
		}
	}
}

func TestTurnLeaseRefreshRevivesItsLeaseUntilAnotherTakesIt(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	c := st.Coordination()
	leaseTaken(t, c, "lease-root", "holder-a", 2*time.Second, true)
	before := time.Now()
	leaseRefreshed(t, c, "lease-root", "holder-a", time.Hour, true)
	if expires := leaseExpiry(t, c, "lease-root", "holder-a"); expires.Before(before.Add(time.Hour - time.Millisecond)) {
		t.Fatalf("1h refresh called at %s set expiry %s", before, expires)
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

// TestTurnLeaseIsKeyedOnTheConversation verifies that compression continuations share their parent's turn lease while branches and
// subagents get separate leases.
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
		t.Fatal("lease acquired via continuation not visible via parent session")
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
		t.Fatalf("continuation lease row count under root conversation = %s, want 1", n)
	}
}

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
		t.Fatalf("TryTurnLease behind open write tx = %v, %v, want fault.ErrContention", won, err)
	}
	if waited >= 5*time.Second {
		t.Fatalf("TryTurnLease with 500ms patience waited %s", waited)
	}
	leaseTaken(t, c, "lease-root", "waiter", authority.TurnLeaseTTL, true)
}

func TestTurnLeaseVerbsReturnStoreFailures(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	c := st.Coordination()
	leaseTaken(t, c, "lease-root", "holder-a", authority.TurnLeaseTTL, true)
	haltWith(st, sessions.Halted(&fault.StoreError{Kind: fault.ErrCorrupt}))
	if won, err := c.TryTurnLease(ctx, "lease-other", "holder-a", authority.TurnLeaseTTL, authority.StorePatience); won ||
		!errors.Is(err, fault.ErrCorrupt) {
		t.Fatalf("TryTurnLease on failed store = %v, %v, want fault.ErrCorrupt", won, err)
	}
	if refreshed, err := c.RefreshTurnLease(ctx, "lease-root", "holder-a", authority.TurnLeaseTTL, 0); refreshed ||
		!errors.Is(err, fault.ErrCorrupt) {
		t.Fatalf("RefreshTurnLease on failed store = %v, %v, want fault.ErrCorrupt", refreshed, err)
	}
	if err := c.ReleaseTurnLease(ctx, "lease-root", "holder-a"); !errors.Is(err, fault.ErrCorrupt) {
		t.Fatalf("ReleaseTurnLease on failed store = %v, want fault.ErrCorrupt", err)
	}
	haltWith(st, nil)
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if expires, err := c.TurnLeaseExpiry(ended, "lease-root", "holder-a"); err == nil {
		t.Fatalf("TurnLeaseExpiry on canceled context = %s, nil, want error", expires)
	}
	if active := c.ActiveTurnLeases(ended, ""); active != nil {
		t.Fatalf("ActiveTurnLeases on canceled context = %v, want nil", active)
	}
	if active := c.ActiveTurnLeases(ctx, ""); !slices.Equal(active, []string{"lease-root"}) {
		t.Fatalf("ActiveTurnLeases = %v, want [lease-root]", active)
	}
}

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
		t.Fatalf("AcquireTurnLease(wait=0) = %v, %v, want false, nil", won, err)
	}
	waits := 0
	wait := authority.LeaseWait{
		TTL:      authority.TurnLeaseTTL,
		Wait:     time.Minute,
		Poll:     10 * time.Millisecond,
		Patience: authority.StorePatience,
		// Release on the first wait callback so the next retry acquires the lease.
		OnWait: func(time.Duration) {
			waits++
			if waits == 1 {
				if err := holding.ReleaseTurnLease(ctx, root, "first-turn"); err != nil {
					t.Errorf("releasing lease during wait failed: %v", err)
				}
			}
		},
	}
	if won, err := authority.AcquireTurnLease(ctx, waiting, root, "second-turn", wait); !won || err != nil || waits == 0 {
		t.Fatalf("AcquireTurnLease(wait) = %v, %v after %d waits, want true after release", won, err, waits)
	}
	leaseRefreshed(t, holding, root, "second-turn", authority.TurnLeaseTTL, true)
	leaseTaken(t, holding, root, "first-turn", authority.TurnLeaseTTL, false)
}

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
		t.Fatalf("empty key wrote %s hygiene rows", n)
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
		t.Fatalf("HygieneStreaks after reset = %v, %v, want %v", streaks, err, want)
	}
}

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
		t.Fatalf("concurrent increments = %v, want [1 2]", seen)
	}
	if streak, err := first.Coordination().IncrementHygiene(ctx, "agent:main:race"); err != nil || streak != 3 {
		t.Fatalf("subsequent increment = %d, %v, want 3", streak, err)
	}
}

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
		t.Fatalf("HygieneStreaks(café) = %v, %v, want %v", streaks, err, want)
	}
	streaks, err = c.HygieneStreaks(ctx, "")
	if err != nil || len(streaks) != len(keys) {
		t.Fatalf("HygieneStreaks('') = %v, %v, want %d keys", streaks, err, len(keys))
	}
}

// TestLeaseExpiryInstants verifies boundary expiry comparisons (upstream test_contender_reclaims_only_strictly_after_expiry and
// test_holder_is_visible_at_exact_expiry).
func TestLeaseExpiryInstants(t *testing.T) {
	t.Parallel()
	const at = 2000.125
	for _, instant := range []struct {
		name        string
		until       float64
		lock, lease bool
	}{
		{"before expiry", at + 0.001, false, false},
		{"at exact expiry", at, false, true},
		{"past expiry", at - 0.001, true, true},
	} {
		if got := lockExpired(instant.until, at); got != instant.lock {
			t.Errorf("lockExpired(%s) = %v, want %v", instant.name, got, instant.lock)
		}
		if got := leaseExpired(instant.until, at); got != instant.lease {
			t.Errorf("leaseExpired(%s) = %v, want %v", instant.name, got, instant.lease)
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
		t.Fatalf("writes under memory lock returned take=%v refresh=%v, want false", won, refreshed)
	}
	for name, err := range map[string]error{"take": takeErr, "refresh": refreshErr, "release": releaseErr} {
		if under, ok := errors.AsType[*memlock.UnderLock](err); !ok || under.Operation != "write" || len(under.Sections) == 0 {
			t.Fatalf("%s under memory lock = %v, want *memlock.UnderLock", name, err)
		}
	}
	lockHolderIs(t, c, "s1", "holder-a")
	lockHolderIs(t, c, "s2", "")
	lockReleased(t, c, "s1", "holder-a")
	lockTaken(t, c, "s2", "holder-a", authority.CompressionLockTTL, true)
}

// TestCompressionLockKeepsHoldersNotProvablyGone checks dead-process reclamation and stale-refresh rejection (upstream
// test_lock_keeps_holders_not_provably_dead, test_lock_reclaims_a_provably_dead_holder_before_expiry, and
// test_refresh_cannot_resurrect_a_lock_already_reclaimed).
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
