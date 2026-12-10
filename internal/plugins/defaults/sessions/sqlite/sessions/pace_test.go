package sessions

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// heldWatch returns a watch whose last scan found another holder of the database file, as a scan does while a writer has it open
func heldWatch() *holderWatch {
	w := &holderWatch{stop: func() {}, done: make(chan struct{})}
	close(w.done)
	w.held.Store(true)
	return w
}

// In the foreground with no other holder there, the chunks run back to back and tell hears the fast pace after each, every chunk twice the
// rows of the one before while each takes far less than its target, up to mostChunk. Once the watch finds a holder, tell hears the slow
// pace, and in the background every chunk goes at the slow pace (upstream test_fts_optimize_progress.py, the foreground never sleeps and a
// writer opening in the middle of the run gets the paced cycle)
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
		t.Errorf("the chunks took %v rows, want %v", sizes, want)
	}
	if len(paces) != len(sizes) || slices.Contains(paces, true) {
		t.Errorf("tell heard the paces %v of a run with no other holder", paces)
	}
	paces = nil
	held := &pacer{rows: firstChunk, watch: heldWatch()}
	if err := held.run(t.Context(), func(int) (bool, error) { return false, nil }, func(slow bool) { paces = append(paces, slow) }); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(paces, []bool{true}) {
		t.Errorf("tell heard %v while another holder is there, want the slow pace", paces)
	}
	if !(&pacer{background: true}).slow() || (&pacer{}).slow() {
		t.Error("the background pace is not slow, or a foreground pacer without a watch is")
	}
}

// A chunk that fails is tried again, so a failure that passes costs the run nothing, and one that fails chunkAttempts times in a row ends
// the run with its error, which a later run resumes from the last commit. A failure that no retry heals ends the run at once: a store
// that stopped saving (upstream test_fts_optimize_progress.py, a chunk that keeps failing ends the run)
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
		t.Fatalf("a chunk that passed on try %d gave %v after %d tries", chunkAttempts, err, tries)
	}
	tries = 0
	if err := p.run(t.Context(), func(int) (bool, error) {
		tries++
		return false, failed
	}, nil); !errors.Is(err, failed) || tries != chunkAttempts {
		t.Fatalf("a chunk that keeps failing gave %v after %d tries, want its error after %d", err, tries, chunkAttempts)
	}
	tries = 0
	if err := p.run(t.Context(), func(int) (bool, error) {
		tries++
		return false, replaced()
	}, nil); !errors.Is(err, sessions.ErrHalted) || tries != 1 {
		t.Fatalf("a chunk on a store that stopped saving gave %v after %d tries, want the halt at once", err, tries)
	}
}

// A vacuum is unsafe while another store of this process has the database open, as it is while another process does, and the holder
// goes once that store closed the file (upstream test_auto_vacuum_in_process_holder_gate.py)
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
			if h.pid == os.Getpid() && strings.Contains(h.target, "another session store of this process") {
				n++
			}
		}
		return n
	}
	if n := inProcess(); n != 1 {
		t.Fatalf("the vacuum blockers count %d other stores of this process, want 1", n)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if n := inProcess(); n != 0 {
		t.Errorf("the vacuum blockers count %d other stores of this process once the other store closed", n)
	}
}

// The compaction verbs of the admin facet: no work on a store whose indexes are whole and work while trash waits, which the notice tells
// too; no layout drift in a store of the declared layout and no message text inside the word index; an optimize that clears the trash and
// leaves no work; a vacuum that merges every index; the logical size the pages make and a free share between none and all; and the
// maintenance lock, which one pass at a time takes (upstream test_maintenance_parity.py)
func TestCompactingVerbs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	upkeepRows(t, st, 5)
	a := admin{st}
	if work, err := a.SearchOptimizable(ctx); err != nil || work {
		t.Fatalf("a store with whole indexes reads work %v, %v", work, err)
	}
	if notice, err := a.SearchNotice(ctx); err != nil || len(notice.Drift) != 0 || notice.Inline || notice.Interrupted {
		t.Fatalf("a store with whole indexes reads the notice %+v, %v", notice, err)
	}
	if drift, err := a.SearchDrift(ctx); err != nil || len(drift) != 0 {
		t.Fatalf("a store of the declared layout reads the drift %v, %v", drift, err)
	}
	storeExec(t, st)(`CREATE TABLE fts_trash_test_messages_fts_data (id INTEGER PRIMARY KEY, block BLOB)`)
	storeExec(t, st)(`INSERT INTO fts_trash_test_messages_fts_data (id) VALUES (1), (2), (3)`)
	if work, err := a.SearchOptimizable(ctx); err != nil || !work {
		t.Fatalf("a store with trash waiting reads work %v, %v", work, err)
	}
	if notice, err := a.SearchNotice(ctx); err != nil || !notice.Interrupted {
		t.Fatalf("a store with trash waiting reads the notice %+v, %v", notice, err)
	}
	var lines []string
	if err := a.OptimizeSearch(ctx, false, func(line string, _ sessions.Tone) { lines = append(lines, line) }); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(lines, func(line string) bool {
		return strings.Contains(line, "Clearing the replaced search index: table 1 of 1")
	}) {
		t.Errorf("the optimize told %v, want the clearing of the trash table", lines)
	}
	if work, err := a.SearchOptimizable(ctx); err != nil || work || len(trashOf(t, st)) != 0 {
		t.Fatalf("the optimize left work %v, %v and the trash %v", work, err, trashOf(t, st))
	}
	if merged, err := a.Vacuum(ctx); err != nil || merged != len(searchTables) {
		t.Fatalf("the vacuum merged %d indexes, %v; want %d", merged, err, len(searchTables))
	}
	pages, size := readCount(t, st, "PRAGMA page_count"), readCount(t, st, "PRAGMA page_size")
	if logical, ok := a.LogicalSize(ctx); !ok || logical != int64(pages*size) {
		t.Errorf("the logical size reads %d, %v; want %d", logical, ok, pages*size)
	}
	if ratio, ok := a.FreeRatio(ctx); !ok || ratio < 0 || ratio > 1 {
		t.Errorf("the free share reads %v, %v", ratio, ok)
	}
	release, ok := a.TryMaintenance(ctx)
	if !ok {
		t.Fatal("the maintenance lock was not taken")
	}
	if again, held := a.TryMaintenance(ctx); held {
		again()
		t.Fatal("a second pass took the maintenance lock while the first held it")
	}
	release()
	again, held := a.TryMaintenance(ctx)
	if !held {
		t.Fatal("the maintenance lock was not taken once released")
	}
	again()
}
