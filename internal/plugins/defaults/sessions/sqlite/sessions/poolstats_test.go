package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// infoLines captures store logs at info level and above during the test.
func infoLines(t *testing.T) *logCapture {
	t.Helper()
	return captureLog(t, zerolog.InfoLevel)
}

// readerOf returns the store's reader pool.
func readerOf(st *store) *sql.DB {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.reader
}

// Verifies that searches are capped at half the reader pool, block until a permit returns, and release permits idempotently.
func TestAdmitHoldsAFifthSearchUntilAPermitReturns(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sessions.db")
	b := budgetOf(path)
	t.Cleanup(func() { leave(path) })
	ctx := t.Context()
	if searchPool != readPool/2 || cap(b.searches) != searchPool {
		t.Fatalf("searches may use %d of %d readers, budget has %d permits", searchPool, readPool, cap(b.searches))
	}
	releases := make([]func(), searchPool)
	for i := range releases {
		release, err := b.admit(ctx)
		if err != nil {
			t.Fatal(err)
		}
		releases[i] = release
	}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if release, err := b.admit(ended); !errors.Is(err, context.Canceled) || release != nil {
		t.Fatalf("canceled search with exhausted permits returned %v", err)
	}
	admitted := make(chan func(), 1)
	go func() {
		release, err := b.admit(ctx)
		if err != nil {
			t.Error(err)
		}
		admitted <- release
	}()
	releases[0]()
	fifth := <-admitted
	if fifth == nil {
		t.Fatal("waiting search was not admitted after a permit was released")
	}
	releases[0]()
	if len(b.searches) != searchPool {
		t.Errorf("second release left %d of %d permits in use, want all", len(b.searches), searchPool)
	}
	for _, release := range append(releases[1:], fifth) {
		release()
	}
	if len(b.searches) != 0 {
		t.Errorf("%d permits remain in use after releasing all searches", len(b.searches))
	}
}

// Verifies that Search acquires a permit before reading, returns context error on cancellation, and releases permits on completion.
func TestSearchWaitsForAPermit(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-open', '1')`)
	b := budgetOf(st.path)
	releases := make([]func(), searchPool)
	for i := range releases {
		release, err := b.admit(ctx)
		if err != nil {
			t.Fatal(err)
		}
		releases[i] = release
	}
	request := &sessionsv1.SearchRequest{Query: "needle"}
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.Search(ended, request); !errors.Is(err, context.Canceled) {
		t.Fatalf("search with exhausted permits returned %v", err)
	}
	releases[0]()
	if _, err := st.Search(ctx, request); err != nil {
		t.Fatal(err)
	}
	if len(b.searches) != searchPool-1 {
		t.Errorf("%d permits in use after search, want %d", len(b.searches), searchPool-1)
	}
	for _, release := range releases[1:] {
		release()
	}
}

// Verifies that borrow tracks active reads, total reads, peak concurrency, and idempotent release calls.
func TestBorrowCountsTheReadsAndTheirPeak(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-open', '1')`)
	b := budgetOf(st.path)
	before := b.stats()
	if before.Cap != readPool {
		t.Fatalf("budget reports %d readers, want %d", before.Cap, readPool)
	}
	var ends []func()
	for range 3 {
		_, done, err := st.read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		ends = append(ends, done)
	}
	during := b.stats()
	if during.Reads != before.Reads+3 || during.InUse != before.InUse+3 || during.Peak < during.InUse {
		t.Errorf("three concurrent reads gave %+v, from %+v", during, before)
	}
	for _, done := range ends {
		done()
	}
	after := b.stats()
	if after.InUse != before.InUse || after.Peak != max(before.Peak, before.InUse+3) {
		t.Errorf("reads after completion gave %+v, from %+v", after, before)
	}
	end, err := b.borrow(ctx, readerOf(st))
	if err != nil {
		t.Fatal(err)
	}
	end()
	end()
	if got := b.stats(); got.InUse != before.InUse || got.Reads != before.Reads+4 {
		t.Errorf("double-released read gave %+v, from %+v", got, before)
	}
}

// Verifies that reads blocking on a full pool count served and unserved waits accurately.
func TestBorrowCountsTheWaitsForAReader(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-open', '1')`)
	b := budgetOf(st.path)
	reader := readerOf(st)
	held := make([]*sql.Conn, 0, readPool)
	defer func() {
		for _, conn := range held {
			conn.Close()
		}
	}()
	for range readPool {
		conn, err := reader.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, conn)
	}
	before := b.stats()
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := st.read(ended); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled read while pool full returned %v", err)
	}
	unserved := b.stats()
	if unserved.Waits != before.Waits+1 || unserved.Unserved != before.Unserved+1 || unserved.Reads != before.Reads ||
		unserved.InUse != before.InUse {
		t.Errorf("unserved read gave %+v, from %+v", unserved, before)
	}
	type result struct {
		done func()
		err  error
	}
	results := make(chan result, 1)
	waiting := reader.Stats().WaitCount
	go func() {
		_, done, err := st.read(ctx)
		results <- result{done, err}
	}()
	// Wait until the pool registers the blocked request before releasing a connection.
	for len(results) == 0 && reader.Stats().WaitCount == waiting {
		runtime.Gosched()
	}
	if err := held[0].Close(); err != nil {
		t.Fatal(err)
	}
	served := <-results
	if served.err != nil {
		t.Fatal(served.err)
	}
	served.done()
	got := b.stats()
	if got.Waits != before.Waits+2 || got.Unserved != before.Unserved+1 || got.Reads != before.Reads+1 || got.InUse != before.InUse ||
		got.Waited < got.Longest {
		t.Errorf("served wait gave %+v, from %+v", got, before)
	}
}

// Verifies that pool stats and saturation warnings are logged at most once per minute after the initial window.
func TestReadPoolLogsAtMostOnceAMinute(t *testing.T) {
	t.Parallel()
	out := infoLines(t)
	path := filepath.Join(t.TempDir(), "sessions.db")
	b := budgetOf(path)
	t.Cleanup(func() { leave(path) })
	const statsLine, waitLine = "Session database read pool", "Session database read pool saturated"
	b.maybeLog()
	if strings.Contains(out.String(), statsLine) {
		t.Fatalf("new file pool logged before first minute: %s", out.String())
	}
	b.mu.Lock()
	b.logged = time.Now().Add(-poolLogEvery - time.Second)
	b.mu.Unlock()
	b.maybeLog()
	b.maybeLog()
	if got := strings.Count(out.String(), statsLine); got != 1 {
		t.Fatalf("pool stats logged %d times within a minute, want 1: %s", got, out.String())
	}
	if want := fmt.Sprintf(`"cap":%d`, readPool); !strings.Contains(out.String(), want) {
		t.Errorf("pool stats line missing %s: %s", want, out.String())
	}
	b.waitedFor(time.Millisecond, true)
	b.waitedFor(2*time.Millisecond, false)
	if got := strings.Count(out.String(), waitLine); got != 1 {
		t.Fatalf("two waits within a minute logged %d times, want 1: %s", got, out.String())
	}
	b.mu.Lock()
	b.busyLogged = time.Now().Add(-poolLogEvery - time.Second)
	b.mu.Unlock()
	b.waitedFor(time.Millisecond, true)
	var lines []string
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.Contains(line, waitLine) {
			lines = append(lines, line)
		}
	}
	if len(lines) != 2 || !strings.Contains(lines[0], `"waits":1`) || !strings.Contains(lines[1], `"waits":2`) {
		t.Errorf("wait log lines did not count waits since last line: %q", lines)
	}
	if got := b.stats(); got.Waits != 3 || got.Unserved != 1 || got.Waited != 4*time.Millisecond || got.Longest != 2*time.Millisecond {
		t.Errorf("three waits (1ms, 2ms, 1ms; one unserved) gave %+v", got)
	}
}

// Verifies that stores opening the same database file share a budget until the last store closes.
func TestABudgetIsSharedByTheStoresOfAFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, _ := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	storeExec(t, first)(`INSERT INTO state_meta (key, value) VALUES ('k13b-first', '1')`)
	storeExec(t, second)(`INSERT INTO state_meta (key, value) VALUES ('k13b-second', '1')`)
	if budgetOf(first.path) != budgetOf(second.path) {
		t.Fatal("two stores on the same file do not share a budget")
	}
	key := fsx.Resolved(first.path)
	stores := func() (int, bool) {
		budgets.Lock()
		defer budgets.Unlock()
		b, ok := budgets.all[key]
		if !ok {
			return 0, false
		}
		return b.stores, true
	}
	if n, ok := stores(); !ok || n != 2 {
		t.Fatalf("budget tracks %d stores (present %v), want 2", n, ok)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if n, ok := stores(); !ok || n != 1 {
		t.Fatalf("after closing first store, budget tracks %d stores (present %v), want 1", n, ok)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if n, ok := stores(); ok {
		t.Errorf("budget remained with %d stores after last store closed", n)
	}
}

// Verifies that distinct path spellings for one file share a budget and leave cleans up all cached paths when the last store closes.
func TestLeaveDropsTheBudgetAfterTheLastStore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "sessions.db")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	other := dir + string(filepath.Separator) + "." + string(filepath.Separator) + "sessions.db"
	key := fsx.Resolved(path)
	look := func() (stores int, kept bool, spellings int) {
		budgets.Lock()
		defer budgets.Unlock()
		if b, ok := budgets.all[key]; ok {
			stores, kept = b.stores, true
		}
		for _, resolved := range budgets.resolved {
			if resolved == key {
				spellings++
			}
		}
		return stores, kept, spellings
	}
	enroll(path)
	enroll(other)
	shared := budgetOf(path)
	if budgetOf(other) != shared {
		t.Fatal("two path spellings for one file created separate budgets")
	}
	if stores, kept, spellings := look(); stores != 2 || !kept || spellings != 2 {
		t.Fatalf("two stores left %d stores, kept %v, %d spellings", stores, kept, spellings)
	}
	leave(path)
	if stores, kept, spellings := look(); stores != 1 || !kept || spellings != 2 {
		t.Fatalf("one remaining store left %d stores, kept %v, %d spellings", stores, kept, spellings)
	}
	if budgetOf(path) != shared {
		t.Fatal("closing one store dropped the budget while another remained open")
	}
	leave(other)
	if stores, kept, spellings := look(); kept || spellings != 0 {
		t.Errorf("closing last store left %d stores, kept %v, %d spellings", stores, kept, spellings)
	}
}
