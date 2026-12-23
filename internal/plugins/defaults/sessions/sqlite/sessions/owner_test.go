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

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// logLines captures warning logs emitted by the store for files or sessions under test.
func logLines(t *testing.T, sessions ...string) *logCapture {
	t.Helper()
	return captureLog(t, zerolog.WarnLevel, sessions...)
}

// slowTranscriptWrite requests a write running a closure transaction.
//
//go:noinline
func slowTranscriptWrite() site { return writeSite(func() {}) }

// waitingWrite requests a write without specifying an inline transaction callback name.
//
//go:noinline
func waitingWrite() site { return writeSite(nil) }

// keepRow is a named transaction callback function.
//
//go:noinline
func keepRow() {}

// namedCallbackWrite requests a write that runs keepRow as its transaction callback.
//
//go:noinline
func namedCallbackWrite() site { return writeSite(keepRow) }

// writeSite formats the external caller and non-closure callback function names, or "?" when empty.
func TestSiteNamesTheAskingFunction(t *testing.T) {
	t.Parallel()
	if got := slowTranscriptWrite().String(); got != "sessions.slowTranscriptWrite" {
		t.Errorf("slowTranscriptWrite site = %q", got)
	}
	if got := waitingWrite().String(); got != "sessions.waitingWrite" {
		t.Errorf("waitingWrite site = %q", got)
	}
	if got := namedCallbackWrite().String(); got != "sessions.namedCallbackWrite -> sessions.keepRow" {
		t.Errorf("namedCallbackWrite site = %q", got)
	}
	if got := (site{}).String(); got != "?" {
		t.Errorf("empty site = %q", got)
	}
}

// ladder skips internal store write-path functions so writeSite resolves to the store method caller.
func TestLadderNamesTheStoreWritePath(t *testing.T) {
	t.Parallel()
	for _, method := range []any{(*store).write, (*store).writeWithin, (*store).once, (*store).read} {
		name := runtime.FuncForPC(reflect.ValueOf(method).Pointer()).Name()
		if !ladder()[name] {
			t.Errorf("write path function %s not skipped by ladder", name)
		}
	}
}

// Contended writes behind an in-process lock holder return busy contention ("this icebath") and throttle holder logs to once per window.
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
		t.Error("external lock holders queried despite in-process lock holder")
		return ""
	}
	err := contended(path, waitingWrite(), 20*time.Second, foreign, busy)
	if !errors.Is(err, fault.ErrContention) || !errors.Is(err, fault.ErrTransient) || !contention(err) {
		t.Errorf("error is not contention: %v", err)
	}
	if got := classify(err); got != fault.CauseLocked {
		t.Errorf("classification = %s, want %s", got, fault.CauseLocked)
	}
	if stored, ok := errors.AsType[*fault.StoreError](err); !ok || stored.Reason != fault.ReasonBusy {
		t.Errorf("error missing ReasonBusy: %v", err)
	}
	if _, ok := errors.AsType[*sqlite.Error](err); !ok {
		t.Errorf("error chain missing sqlite.Error: %v", err)
	}
	if !strings.Contains(err.Error(), "this icebath") || strings.Contains(err.Error(), "another icebath") {
		t.Errorf("refusal does not mention in-process icebath holder: %q", err.Error())
	}
	logged := out.String()
	if strings.Count(logged, `"holder":`) != 1 {
		t.Fatalf("holder logged %d times, want 1: %s", strings.Count(logged, `"holder":`), logged)
	}
	for _, want := range []string{`"holder":"sessions.slowTranscriptWrite"`, `"waiter":"sessions.waitingWrite"`, `"held":`, path} {
		if !strings.Contains(logged, want) {
			t.Errorf("holder log missing %s: %s", want, logged)
		}
	}
	if strings.Contains(logged, "INSERT") {
		t.Errorf("holder log contains SQL statement: %s", logged)
	}
	contended(path, waitingWrite(), 20*time.Second, foreign, busy)
	if got := strings.Count(out.String(), `"holder":`); got != 1 {
		t.Errorf("holder logged %d times within one window, want 1", got)
	}
	ownerLog.Lock()
	if ownerLog.at == nil {
		ownerLog.at = map[string]time.Time{}
	}
	ownerLog.at[path] = time.Now().Add(-ownerLogEvery - time.Second)
	ownerLog.Unlock()
	contended(path, waitingWrite(), 20*time.Second, foreign, busy)
	if got := strings.Count(out.String(), `"holder":`); got != 2 {
		t.Errorf("holder logged %d times after window elapsed, want 2", got)
	}
	newer := hold(path, waitingWrite())
	release()
	if held, ok := ownerOf(path); !ok || held.at.String() != "sessions.waitingWrite" {
		t.Errorf("stale release cleared newer holder")
	}
	newer()
	if _, ok := ownerOf(path); ok {
		t.Errorf("holder remained recorded after release")
	}
}

// External lock contention looks up process holders on every timeout and reports "another icebath".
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
		t.Errorf("holders looked up %d times; log: %s", asked, out.String())
	}
	if !errors.Is(err, fault.ErrContention) || !strings.Contains(err.Error(), "another icebath") {
		t.Errorf("unexpected refusal = %v", err)
	}
	if err := contended(path, waitingWrite(), 20*time.Second, nil, busy); !errors.Is(err, fault.ErrContention) {
		t.Errorf("refusal without holder callback = %v", err)
	}
}

// Writer connection occupancy is tracked from acquisition (before lock wait) until release, and throttled in logs per window
// (upstream test_refusal_names_the_in_process_holder_without_sql_or_values, test_holder_record_is_cleared_after_release).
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
	// External connection owns lock, so this write cannot have acquired the write lock yet.
	if _, locked := ownerOf(path); locked {
		t.Error("write waiting on external lock is recorded as lock holder")
	}
	if !strings.Contains(occupant.at.String(), "TestWriterConnectionNamesItsHolderBeforeItBegins") {
		t.Errorf("writer connection holder = %q, want test caller", occupant.at.String())
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	if _, ok := occupantOf(db); ok {
		t.Error("writer connection holder remained recorded after commit")
	}
	out := logLines(t)
	release := occupy(db, namedCallbackWrite())
	err = st.heldHere(db, waitingWrite(), 50*time.Millisecond, errWriterBusy)
	again := st.heldHere(db, waitingWrite(), 50*time.Millisecond, errWriterBusy)
	release()
	for _, refused := range []error{err, again} {
		if !errors.Is(refused, fault.ErrContention) || !errors.Is(refused, errWriterBusy) || classify(refused) != fault.CauseLocked {
			t.Fatalf("write behind busy writer connection returned %v", refused)
		}
		if !strings.Contains(refused.Error(), "another write in this icebath process") {
			t.Errorf("refusal missing in-process icebath message: %q", refused.Error())
		}
	}
	logged := out.String()
	for _, name := range []string{"namedCallbackWrite", "keepRow", "waitingWrite", `"held"`} {
		if !strings.Contains(logged, name) {
			t.Errorf("refused write log missing %s: %s", name, logged)
		}
	}
	if lines := strings.Count(strings.TrimSpace(logged), "\n") + 1; lines != 1 {
		t.Errorf("consecutive refusals logged %d lines, want 1: %s", lines, logged)
	}
	ownerLog.Lock()
	delete(ownerLog.at, path)
	ownerLog.Unlock()
	out.Reset()
	if err := st.heldHere(db, waitingWrite(), 50*time.Millisecond, errWriterBusy); !errors.Is(err, fault.ErrContention) {
		t.Fatalf("write behind maintenance returned %v", err)
	}
	if !strings.Contains(out.String(), "maintenance") || strings.Contains(out.String(), "namedCallbackWrite") {
		t.Errorf("write behind maintenance logged %s", out.String())
	}
}
