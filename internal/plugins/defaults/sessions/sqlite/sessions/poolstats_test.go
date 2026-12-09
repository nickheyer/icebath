package sessions

import (
	"bytes"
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
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// infoLines captures what the store logs at the info level and above while the test runs
func infoLines(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	was := log.Logger
	log.Logger = zerolog.New(&out).Level(zerolog.InfoLevel)
	t.Cleanup(func() { log.Logger = was })
	return &out
}

// readerOf returns the readers of the file the store has open
func readerOf(st *store) *sql.DB {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.reader
}

// Searches hold at most half of the readers of a file: with every search permit out another search waits, and it goes once a permit
// comes back, however long that takes. A release gives its permit back once however often it is called (upstream
// test_search_burst_leaves_reads_and_writes_available and test_a_search_waits_for_a_permit_with_no_deadline)
func TestAdmitHoldsAFifthSearchUntilAPermitReturns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	b := budgetOf(path)
	t.Cleanup(func() { leave(path) })
	ctx := t.Context()
	if searchPool != readPool/2 || cap(b.searches) != searchPool {
		t.Fatalf("searches may hold %d of the %d readers, and the budget has %d permits", searchPool, readPool, cap(b.searches))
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
		t.Fatalf("a search whose context ended while every permit was out answered %v", err)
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
		t.Fatal("the waiting search was not admitted once a permit came back")
	}
	releases[0]()
	if len(b.searches) != searchPool {
		t.Errorf("a second release of one permit left %d of the %d permits out, want every one", len(b.searches), searchPool)
	}
	for _, release := range append(releases[1:], fifth) {
		release()
	}
	if len(b.searches) != 0 {
		t.Errorf("%d permits are out after every search let go", len(b.searches))
	}
}

// A search takes a permit of the file the store has open before it reads, and gives it back once it is done: with every permit out a
// search whose context ends fails with the context's error, and one with a permit free answers
func TestSearchWaitsForAPermit(t *testing.T) {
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
		t.Fatalf("a search with every permit out answered %v", err)
	}
	releases[0]()
	if _, err := st.Search(ctx, request); err != nil {
		t.Fatal(err)
	}
	if len(b.searches) != searchPool-1 {
		t.Errorf("%d permits are out after the search, want the %d it did not take", len(b.searches), searchPool-1)
	}
	for _, release := range releases[1:] {
		release()
	}
}

// A read counts on the budget of its file from its start to its end: the reads, how many run at once and the most there were at once.
// The release that ends a read counts it once however often it is called (upstream _PathReadBudget.note_borrow and note_return)
func TestBorrowCountsTheReadsAndTheirPeak(t *testing.T) {
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('k13b-open', '1')`)
	b := budgetOf(st.path)
	before := b.stats()
	if before.Cap != readPool {
		t.Fatalf("the budget says the file has %d readers, want %d", before.Cap, readPool)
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
		t.Errorf("three reads at once count %+v, from %+v", during, before)
	}
	for _, done := range ends {
		done()
	}
	after := b.stats()
	if after.InUse != before.InUse || after.Peak != max(before.Peak, before.InUse+3) {
		t.Errorf("the reads that ended count %+v, from %+v", after, before)
	}
	end, err := b.borrow(ctx, readerOf(st))
	if err != nil {
		t.Fatal(err)
	}
	end()
	end()
	if got := b.stats(); got.InUse != before.InUse || got.Reads != before.Reads+4 {
		t.Errorf("a read ended twice counts %+v, from %+v", got, before)
	}
}

// A read that finds every reader held waits for one and counts the wait. One whose context ends first counts as unserved and fails with
// the context's error, and one that a reader given back serves counts as served (upstream test_a_wait_served_by_a_returned_reader_is_counted
// and test_a_wait_that_runs_out_and_takes_the_writer_is_counted)
func TestBorrowCountsTheWaitsForAReader(t *testing.T) {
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
		t.Fatalf("a read whose context ended while every reader was held answered %v", err)
	}
	unserved := b.stats()
	if unserved.Waits != before.Waits+1 || unserved.Unserved != before.Unserved+1 || unserved.Reads != before.Reads ||
		unserved.InUse != before.InUse {
		t.Errorf("a read that got no reader counts %+v, from %+v", unserved, before)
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
	// The pool counts the request of the read once it waits, and the reader given back then serves it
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
		t.Errorf("a read a reader given back served counts %+v, from %+v", got, before)
	}
}

// The log tells how the readers of a file did at most once a minute, and never in the first minute of the file. It says that reads waited
// for a reader at once, then at most once a minute with the waits since its last line (upstream
// test_the_stats_line_waits_one_window_after_the_first_read and test_pool_exhaustion_warns_once_per_window_with_a_count)
func TestReadPoolLogsAtMostOnceAMinute(t *testing.T) {
	out := infoLines(t)
	path := filepath.Join(t.TempDir(), "sessions.db")
	b := budgetOf(path)
	t.Cleanup(func() { leave(path) })
	const statsLine, waitLine = "Session database read pool", "Every reader of the session database was busy"
	b.maybeLog()
	if strings.Contains(out.String(), statsLine) {
		t.Fatalf("the readers of a new file were logged before a minute passed: %s", out.String())
	}
	b.mu.Lock()
	b.logged = time.Now().Add(-poolLogEvery - time.Second)
	b.mu.Unlock()
	b.maybeLog()
	b.maybeLog()
	if got := strings.Count(out.String(), statsLine); got != 1 {
		t.Fatalf("the readers were logged %d times within a minute, want once: %s", got, out.String())
	}
	if want := fmt.Sprintf(`"cap":%d`, readPool); !strings.Contains(out.String(), want) {
		t.Errorf("the line about the readers lacks %s: %s", want, out.String())
	}
	b.waitedFor(time.Millisecond, true)
	b.waitedFor(2*time.Millisecond, false)
	if got := strings.Count(out.String(), waitLine); got != 1 {
		t.Fatalf("two waits within a minute were logged %d times, want once: %s", got, out.String())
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
		t.Errorf("the lines about waits do not count the waits since the last line: %q", lines)
	}
	if got := b.stats(); got.Waits != 3 || got.Unserved != 1 || got.Waited != 4*time.Millisecond || got.Longest != 2*time.Millisecond {
		t.Errorf("three waits of 1, 2 and 1 ms, one unserved, count %+v", got)
	}
}

// The stores of this process that have one database file open share its budget, and the budget goes with the last of them (upstream
// _read_budget_for and its budget map, which keeps a budget only while a handle on the file lives)
func TestABudgetIsSharedByTheStoresOfAFile(t *testing.T) {
	dir := t.TempDir()
	first, _ := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	storeExec(t, first)(`INSERT INTO state_meta (key, value) VALUES ('k13b-first', '1')`)
	storeExec(t, second)(`INSERT INTO state_meta (key, value) VALUES ('k13b-second', '1')`)
	if budgetOf(first.path) != budgetOf(second.path) {
		t.Fatal("two stores of one file count their reads apart")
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
		t.Fatalf("the budget counts %d stores (kept %v), want 2", n, ok)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if n, ok := stores(); !ok || n != 1 {
		t.Fatalf("after one store let the file go the budget counts %d stores (kept %v), want 1", n, ok)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if n, ok := stores(); ok {
		t.Errorf("the budget stays with %d stores after the last store let the file go", n)
	}
}

// Two spellings of one file share its budget. While any store has the file open the budget keeps every spelling resolved as it was, and
// leave drops the budget and the spellings with the last store
func TestLeaveDropsTheBudgetAfterTheLastStore(t *testing.T) {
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
		t.Fatal("two spellings of one file have a budget each")
	}
	if stores, kept, spellings := look(); stores != 2 || !kept || spellings != 2 {
		t.Fatalf("two stores of the file left %d stores, kept %v, %d spellings", stores, kept, spellings)
	}
	leave(path)
	if stores, kept, spellings := look(); stores != 1 || !kept || spellings != 2 {
		t.Fatalf("one store left of two leaves %d stores, kept %v, %d spellings", stores, kept, spellings)
	}
	if budgetOf(path) != shared {
		t.Fatal("the store that let the file go took the budget of the one that has it open")
	}
	leave(other)
	if stores, kept, spellings := look(); kept || spellings != 0 {
		t.Errorf("the last store gone leaves %d stores, kept %v, %d spellings", stores, kept, spellings)
	}
}
