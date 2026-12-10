package sessions

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// logLines captures the warnings the store logs while the test runs about a database file in the test's own folders, or about one of the
// sessions
func logLines(t *testing.T, sessions ...string) *logCapture {
	t.Helper()
	return captureLog(t, zerolog.WarnLevel, sessions...)
}

// slowTranscriptWrite asks for a write whose transaction runs a closure of its own
//
//go:noinline
func slowTranscriptWrite() site { return writeSite(func() {}) }

// waitingWrite asks for a write without naming what runs inside its transaction
//
//go:noinline
func waitingWrite() site { return writeSite(nil) }

// keepRow is a named function that a write runs inside its transaction
//
//go:noinline
func keepRow() {}

// namedCallbackWrite asks for a write that runs keepRow inside its transaction
//
//go:noinline
func namedCallbackWrite() site { return writeSite(keepRow) }

// A site names the function that asked for the write, and after an arrow the function run inside the transaction unless it is a closure
// of the first. A site with nothing in it is a question mark
func TestSiteNamesTheAskingFunction(t *testing.T) {
	t.Parallel()
	if got := slowTranscriptWrite().String(); got != "sessions.slowTranscriptWrite" {
		t.Errorf("a write asked for by slowTranscriptWrite names %q", got)
	}
	if got := waitingWrite().String(); got != "sessions.waitingWrite" {
		t.Errorf("a write asked for by waitingWrite names %q", got)
	}
	if got := namedCallbackWrite().String(); got != "sessions.namedCallbackWrite -> sessions.keepRow" {
		t.Errorf("a write that runs keepRow names %q", got)
	}
	if got := (site{}).String(); got != "?" {
		t.Errorf("an empty site names %q", got)
	}
}

// The functions a site passes over are the store's own write path, so a site names the store verb that asked for the write
func TestLadderNamesTheStoreWritePath(t *testing.T) {
	t.Parallel()
	for _, method := range []any{(*store).write, (*store).writeWithin, (*store).once, (*store).read} {
		name := runtime.FuncForPC(reflect.ValueOf(method).Pointer()).Name()
		if !ladder[name] {
			t.Errorf("the write path function %s is not passed over", name)
		}
	}
}

// A write that gives up while another write of this process holds the lock is contention with the busy reason, which classifies as
// locked and says the holder is in this icebath. The log names the holder and the waiter by function and the time held, with no
// statement or value, once each window for the file. A release removes only its own record
func TestContentionInThisProcessNamesItsHolder(t *testing.T) {
	t.Parallel()
	out := logLines(t)
	path := filepath.Join(t.TempDir(), "sessions.db")
	t.Cleanup(func() {
		ownerLog.Lock()
		delete(ownerLog.at, path)
		ownerLog.Unlock()
	})
	release := hold(path, slowTranscriptWrite())
	defer release()
	_, busy := sqliteBusy(t)
	foreign := func() string {
		t.Error("the processes holding the file were looked up while a write of this process holds it")
		return ""
	}
	err := contended(path, waitingWrite(), 20*time.Second, foreign, busy)
	if !errors.Is(err, fault.ErrContention) || !errors.Is(err, fault.ErrTransient) || !contention(err) {
		t.Errorf("the refusal is not contention: %v", err)
	}
	if got := classify(err); got != fault.CauseLocked {
		t.Errorf("the refusal classifies as %s, want %s", got, fault.CauseLocked)
	}
	if stored, ok := errors.AsType[*fault.StoreError](err); !ok || stored.Reason != fault.ReasonBusy {
		t.Errorf("the refusal has no busy reason: %v", err)
	}
	if _, ok := errors.AsType[*sqlite.Error](err); !ok {
		t.Errorf("SQLite's error is not in the chain of %v", err)
	}
	if !strings.Contains(err.Error(), "this icebath") || strings.Contains(err.Error(), "another icebath") {
		t.Errorf("the refusal does not say the holder is in this icebath: %q", err.Error())
	}
	logged := out.String()
	if strings.Count(logged, `"holder":`) != 1 {
		t.Fatalf("the holder was logged %d times, want once: %s", strings.Count(logged, `"holder":`), logged)
	}
	for _, want := range []string{`"holder":"sessions.slowTranscriptWrite"`, `"waiter":"sessions.waitingWrite"`, `"held":`, path} {
		if !strings.Contains(logged, want) {
			t.Errorf("the holder line lacks %s: %s", want, logged)
		}
	}
	if strings.Contains(logged, "INSERT") {
		t.Errorf("the holder line holds a statement: %s", logged)
	}
	contended(path, waitingWrite(), 20*time.Second, foreign, busy)
	if got := strings.Count(out.String(), `"holder":`); got != 1 {
		t.Errorf("the holder was logged %d times within one window, want once", got)
	}
	ownerLog.Lock()
	ownerLog.at[path] = time.Now().Add(-ownerLogEvery - time.Second)
	ownerLog.Unlock()
	contended(path, waitingWrite(), 20*time.Second, foreign, busy)
	if got := strings.Count(out.String(), `"holder":`); got != 2 {
		t.Errorf("the holder was logged %d times once the window passed, want twice", got)
	}
	newer := hold(path, waitingWrite())
	release()
	if held, ok := ownerOf(path); !ok || held.at.String() != "sessions.waitingWrite" {
		t.Errorf("an older release removed the newer holder")
	}
	newer()
	if _, ok := ownerOf(path); ok {
		t.Errorf("the holder stays after its release")
	}
}

// A write that gives up while no write of this process holds the lock logs the processes that hold the file, as many times as it gives
// up, and says another icebath holds it
func TestContentionFromAnotherProcessDescribesItsHolders(t *testing.T) {
	t.Parallel()
	out := logLines(t)
	path := filepath.Join(t.TempDir(), "sessions.db")
	_, busy := sqliteBusy(t)
	asked := 0
	holders := func() string {
		asked++
		return "PID 7 (icebath) has RESERVED lock on sessions.db"
	}
	err := contended(path, waitingWrite(), 20*time.Second, holders, busy)
	if asked != 1 || !strings.Contains(out.String(), "PID 7 (icebath)") {
		t.Errorf("the holders were looked up %d times and logged as %s", asked, out.String())
	}
	if !errors.Is(err, fault.ErrContention) || !strings.Contains(err.Error(), "another icebath") {
		t.Errorf("the refusal is %v", err)
	}
	if err := contended(path, waitingWrite(), 20*time.Second, nil, busy); !errors.Is(err, fault.ErrContention) {
		t.Errorf("a refusal with nothing to describe the holders is %v", err)
	}
}

// A write holds the writer connection from the moment it takes it, also while it still waits for another process's lock and holds no lock
// of its own, and the record goes with the connection. A write that waits its whole patience for the connection names that holder in
// the log, once each ownerLogEvery for the file, and without a holder it names the maintenance of this process (upstream
// test_refusal_names_the_in_process_holder_without_sql_or_values and test_holder_record_is_cleared_after_release, with the holder
// recorded from the writer mutex's acquisition as upstream writer_mutex_until records it)
func TestWriterConnectionNamesItsHolderBeforeItBegins(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	storeExec(t, st)(`INSERT INTO state_meta (key, value) VALUES ('g5f-open', '1')`)
	st.mu.Lock()
	db, path := st.db, st.path
	st.mu.Unlock()
	address, err := sqlitex.URI(path, "_pragma=busy_timeout(0)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	blocker, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	lock, err := blocker.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	wrote := make(chan error, 1)
	go func() {
		wrote <- st.writeWithin(ctx, writePatience, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES ('g5f-held', '1')`)
			return err
		})
	}()
	var occupant *owner
	for occupant == nil {
		if found, ok := occupantOf(db); ok {
			occupant = found
		}
		runtime.Gosched()
	}
	// Another connection holds the lock, so the write that took the writer connection can't have begun
	if _, locked := ownerOf(path); locked {
		t.Error("a write that still waits for another process's lock is recorded as the holder of the lock")
	}
	if !strings.Contains(occupant.at.String(), "TestWriterConnectionNamesItsHolderBeforeItBegins") {
		t.Errorf("the holder of the writer connection is %q, not the test that asked for the write", occupant.at.String())
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	if _, ok := occupantOf(db); ok {
		t.Error("the holder of the writer connection stays after its write committed")
	}
	out := logLines(t)
	release := occupy(db, namedCallbackWrite())
	err = st.heldHere(db, waitingWrite(), 50*time.Millisecond, errWriterBusy)
	again := st.heldHere(db, waitingWrite(), 50*time.Millisecond, errWriterBusy)
	release()
	for _, refused := range []error{err, again} {
		if !errors.Is(refused, fault.ErrContention) || !errors.Is(refused, errWriterBusy) || classify(refused) != fault.CauseLocked {
			t.Fatalf("a write behind the writer connection answered %v", refused)
		}
		if !strings.Contains(refused.Error(), "another write of this icebath") {
			t.Errorf("the refusal does not say a write of this icebath holds the connection: %q", refused.Error())
		}
	}
	logged := out.String()
	for _, name := range []string{"namedCallbackWrite", "keepRow", "waitingWrite", `"held"`} {
		if !strings.Contains(logged, name) {
			t.Errorf("the log of the refused write lacks %s: %s", name, logged)
		}
	}
	if lines := strings.Count(strings.TrimSpace(logged), "\n") + 1; lines != 1 {
		t.Errorf("two refusals in a row logged %d lines, want 1: %s", lines, logged)
	}
	ownerLog.Lock()
	delete(ownerLog.at, path)
	ownerLog.Unlock()
	out.Reset()
	if err := st.heldHere(db, waitingWrite(), 50*time.Millisecond, errWriterBusy); !errors.Is(err, fault.ErrContention) {
		t.Fatalf("a write behind maintenance answered %v", err)
	}
	if !strings.Contains(out.String(), "maintenance") || strings.Contains(out.String(), "namedCallbackWrite") {
		t.Errorf("a write behind maintenance logged %s", out.String())
	}
}
