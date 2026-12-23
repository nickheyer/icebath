package sessions

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// heldWatch returns a watch that detected an active file holder on its initial scan.
func heldWatch() *holderWatch {
	w := &holderWatch{stop: func() {}, done: make(chan struct{})}
	close(w.done)
	w.held.Store(true)
	return w
}

// Uncontended foreground runs execute chunks back-to-back with doubling sizes up to mostChunk, while holder detection or
// background mode switches to slow pacing (upstream test_fts_optimize_progress.py).
func TestPacerRunsChunksBackToBackUntilAHolderAppears(t *testing.T) {
	t.Parallel()
	p := &pacer{rows: firstChunk}
	var sizes []int
	var paces []bool
	if err := p.run(t.Context(), func(rows int) (bool, error) {
		sizes = append(sizes, rows)
		return len(sizes) < 10, nil
	}, func(slow bool) { paces = append(paces, slow) }); err != nil {
		t.Fatal(err)
	}
	if want := []int{500, 1000, 2000, 4000, 8000, 16000, 32000, 64000, mostChunk, mostChunk}; !slices.Equal(sizes, want) {
		t.Errorf("chunk sizes = %v, want %v", sizes, want)
	}
	if len(paces) != len(sizes) || slices.Contains(paces, true) {
		t.Errorf("uncontended paces = %v, want fast only", paces)
	}
	paces = nil
	held := &pacer{rows: firstChunk, watch: heldWatch()}
	if err := held.run(t.Context(), func(int) (bool, error) { return false, nil }, func(slow bool) { paces = append(paces, slow) }); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(paces, []bool{true}) {
		t.Errorf("contended paces = %v, want slow", paces)
	}
	if !(&pacer{background: true}).slow() || (&pacer{}).slow() {
		t.Error("expected background pace slow and uncontended foreground pace fast")
	}
}

// Transient chunk failures retry up to chunkAttempts before returning the error. Halted stores abort immediately
// (upstream test_fts_optimize_progress.py).
func TestPacerRetriesAFailingChunkAndThenGivesUp(t *testing.T) {
	t.Parallel()
	failed := errors.New("database is locked")
	p := &pacer{rows: firstChunk}
	tries := 0
	if err := p.run(t.Context(), func(int) (bool, error) {
		tries++
		if tries < chunkAttempts {
			return false, failed
		}
		return false, nil
	}, nil); err != nil || tries != chunkAttempts {
		t.Fatalf("chunk succeeding on try %d returned %v after %d tries", chunkAttempts, err, tries)
	}
	tries = 0
	if err := p.run(t.Context(), func(int) (bool, error) {
		tries++
		return false, failed
	}, nil); !errors.Is(err, failed) || tries != chunkAttempts {
		t.Fatalf("failing chunk returned %v after %d tries, want error after %d", err, tries, chunkAttempts)
	}
	tries = 0
	if err := p.run(t.Context(), func(int) (bool, error) {
		tries++
		return false, replaced()
	}, nil); !errors.Is(err, sessions.ErrHalted) || tries != 1 {
		t.Fatalf("chunk on halted store returned %v after %d tries, want ErrHalted immediately", err, tries)
	}
}

// VacuumBlockers detects other open in-process stores holding the database and clears once closed
// (upstream test_auto_vacuum_in_process_holder_gate.py).
func TestVacuumBlockersCountAnotherStoreOfThisProcess(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, _ := openTestStore(t, dir)
	second, _ := openTestStore(t, dir)
	upkeepRows(t, first, 1)
	readCount(t, second, `SELECT COUNT(*) FROM sessions`)
	inProcess := func() int {
		n := 0
		for _, h := range first.vacuumBlockers(first.path) {
			if h.pid == os.Getpid() && strings.Contains(h.target, "another session store in this process") {
				n++
			}
		}
		return n
	}
	if n := inProcess(); n != 1 {
		t.Fatalf("VacuumBlockers() returned %d in-process stores, want 1", n)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if n := inProcess(); n != 0 {
		t.Errorf("VacuumBlockers() returned %d in-process stores after close, want 0", n)
	}
}

// Admin maintenance methods report FTS state, detect drift/inline-text/trash, optimize trash tables, vacuum indexes,
// report logical size and free ratio, and enforce exclusive TryMaintenance locking (upstream test_maintenance_parity.py).
func TestCompactingVerbs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	upkeepRows(t, st, 5)
	a := admin{st}
	if work, err := a.SearchOptimizable(ctx); err != nil || work {
		t.Fatalf("clean store SearchOptimizable = %v, %v", work, err)
	}
	if notice, err := a.SearchNotice(ctx); err != nil || len(notice.Drift) != 0 || notice.Inline || notice.Interrupted {
		t.Fatalf("clean store SearchNotice = %+v, %v", notice, err)
	}
	if drift, err := a.SearchDrift(ctx); err != nil || len(drift) != 0 {
		t.Fatalf("current schema SearchDrift = %v, %v", drift, err)
	}
	storeExec(t, st)(`CREATE TABLE fts_trash_test_messages_fts_data (id INTEGER PRIMARY KEY, block BLOB)`)
	storeExec(t, st)(`INSERT INTO fts_trash_test_messages_fts_data (id) VALUES (1), (2), (3)`)
	if work, err := a.SearchOptimizable(ctx); err != nil || !work {
		t.Fatalf("trash-pending store SearchOptimizable = %v, %v", work, err)
	}
	if notice, err := a.SearchNotice(ctx); err != nil || !notice.Interrupted {
		t.Fatalf("trash-pending store SearchNotice = %+v, %v", notice, err)
	}
	var lines []string
	if err := a.OptimizeSearch(ctx, false, func(line string, _ sessions.Tone) { lines = append(lines, line) }); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(lines, func(line string) bool {
		return strings.Contains(line, "Clearing the replaced search index: table 1 of 1")
	}) {
		t.Errorf("OptimizeSearch progress = %v, want trash table clearing", lines)
	}
	if work, err := a.SearchOptimizable(ctx); err != nil || work || len(trashOf(t, st)) != 0 {
		t.Fatalf("post-optimize SearchOptimizable = %v, %v, trash = %v", work, err, trashOf(t, st))
	}
	if merged, err := a.Vacuum(ctx); err != nil || merged != len(searchTables) {
		t.Fatalf("Vacuum merged %d indexes, %v; want %d", merged, err, len(searchTables))
	}
	pages, size := readCount(t, st, "PRAGMA page_count"), readCount(t, st, "PRAGMA page_size")
	if logical, ok := a.LogicalSize(ctx); !ok || logical != int64(pages*size) {
		t.Errorf("LogicalSize = %d, %v; want %d", logical, ok, pages*size)
	}
	if ratio, ok := a.FreeRatio(ctx); !ok || ratio < 0 || ratio > 1 {
		t.Errorf("FreeRatio = %v, %v", ratio, ok)
	}
	release, ok := a.TryMaintenance(ctx)
	if !ok {
		t.Fatal("TryMaintenance failed on unlocked store")
	}
	if again, locked := a.TryMaintenance(ctx); locked {
		again()
		t.Fatal("second concurrent TryMaintenance succeeded while locked")
	}
	release()
	again, held := a.TryMaintenance(ctx)
	if !held {
		t.Fatal("TryMaintenance failed after lock release")
	}
	again()
}
