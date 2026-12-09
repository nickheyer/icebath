package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// settingsOf returns a temporary settings folder for the test.
func settingsOf(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	return dir
}

// A runner on the settings folder with the registrants given, the profile default in use, not started
func runnerOn(t *testing.T, dir string, registrants ...Registrant) (*Runner, *config.Config) {
	t.Helper()
	cfg := config.New(dir)
	rn := New(cfg, nil, &sessions.Registry{}, nil)
	for _, registrant := range registrants {
		rn.Register(registrant)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return rn, cfg
}

// die ends the runner the way a dead process ends: it releases every lock it holds and finishes or writes nothing.
func die(rn *Runner) {
	rn.mu.Lock()
	for _, run := range rn.live {
		if run.held != nil {
			run.held()
		}
		if run.place != nil {
			run.place()
		}
	}
	for profile := range rn.claims {
		rn.letGo(profile)
	}
	rn.mu.Unlock()
	rn.services.mu.Lock()
	held := rn.services.held
	rn.services.held = nil
	rn.services.mu.Unlock()
	if held != nil {
		held()
	}
}

// seenTry is one delivery try that a place received.
type seenTry struct {
	at             time.Time
	rest, id, text string
}

// place is a delivery target that records every try and fails when the fail function returns an error.
type place struct {
	mu    sync.Mutex
	tries []seenTry
	fail  func(n int) error
}

func (p *place) deliver(_ context.Context, _ *config.Config, rest string, delivery Delivery) error {
	p.mu.Lock()
	p.tries = append(p.tries, seenTry{at: time.Now(), rest: rest, id: delivery.ID, text: delivery.Text})
	n := len(p.tries)
	p.mu.Unlock()
	if p.fail != nil {
		return p.fail(n)
	}
	return nil
}

func (p *place) seen() []seenTry {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]seenTry(nil), p.tries...)
}

// places are the delivery targets for a test: flaky fails until the test changes it, and refusing refuses every result for good.
type places struct {
	flaky, refusing *place
}

func (places) Sources() []Source { return nil }

func (p places) Targets(*config.Config) []Target {
	return []Target{{Kind: "flaky", Deliver: p.flaky.deliver}, {Kind: "refusing", Deliver: p.refusing.deliver}}
}

func unreachable(int) error { return errors.New("The chat app is down.") }

func TestResultsWaitOnDiskThroughAStop(t *testing.T) {
	t.Run("a result waiting to be tried again is tried by the next icebath, once, at its time, to the same place", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := settingsOf(t)
			first := &place{fail: unreachable}
			refused := &place{fail: func(int) error { return Permanent(errors.New("There is no such chat.")) }}
			a, cfg := runnerOn(t, dir, places{flaky: first, refusing: refused})
			a.Start(t.Context())
			began := time.Now()
			a.Deliver(nil, cfg, "flaky:home,refusing:nowhere", Delivery{Title: "Digest", Text: "The news.", Source: "test"}, nil)
			synctest.Wait()
			if len(first.seen()) != 1 || len(refused.seen()) != 1 {
				t.Fatalf("first tries: %d and %d, want one each", len(first.seen()), len(refused.seen()))
			}
			time.Sleep(5 * time.Second)
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			second := &place{}
			refusedAgain := &place{}
			b, cfgB := runnerOn(t, dir, places{flaky: second, refusing: refusedAgain})
			b.Start(t.Context())
			time.Sleep(time.Until(began.Add(29 * time.Second)))
			synctest.Wait()
			if got := second.seen(); len(got) != 0 {
				t.Fatalf("tried again before its time: %+v", got)
			}
			time.Sleep(2 * time.Second)
			synctest.Wait()
			got := second.seen()
			if len(got) != 1 || got[0].rest != "home" || got[0].text != "The news." || got[0].id != first.seen()[0].id {
				t.Fatalf("the next icebath's tries: %+v, want a single try to home with the first try's id %s", got, first.seen()[0].id)
			}
			if !got[0].at.Equal(began.Add(30 * time.Second)) {
				t.Fatalf("tried again at %v, want 30 s after the first try at %v", got[0].at, began)
			}
			time.Sleep(10 * time.Minute)
			synctest.Wait()
			if len(second.seen()) != 1 || len(refusedAgain.seen()) != 0 {
				t.Fatalf("after it went: %d tries at the place, %d at the place given up, want 1 and 0", len(second.seen()), len(refusedAgain.seen()))
			}
			rows, err := b.Deliveries(cfgB, "", 0)
			if err != nil {
				t.Fatal(err)
			}
			states := map[string]Queued{}
			for _, row := range rows {
				states[row.Address] = row
			}
			if home := states["flaky:home"]; home.State != DeliveryDelivered || home.Tries != 2 {
				t.Fatalf("the result that went: %+v", home)
			}
			if nowhere := states["refusing:nowhere"]; nowhere.State != DeliveryFailed || nowhere.Tries != 1 ||
				!strings.Contains(nowhere.Err, "There is no such chat.") {
				t.Fatalf("the result given up: %+v", nowhere)
			}
			tries, err := b.Attempts(cfgB, Query{Kind: KindDelivery})
			if err != nil {
				t.Fatal(err)
			}
			if len(tries) != 3 || tries[0].Status != AttemptCompleted || tries[0].Number != 2 || tries[0].Address != "flaky:home" {
				t.Fatalf("the tries in the ledger: %+v", tries)
			}
			if err := b.Close(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
		})
	})

	t.Run("a result the emergency stop holds waits on disk, untried, and goes once the next icebath is not held", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := settingsOf(t)
			first := &place{fail: unreachable}
			a, cfg := runnerOn(t, dir, places{flaky: first, refusing: &place{}})
			a.Pausing(func(string) string { return "icebath is paused." })
			a.Start(t.Context())
			a.Deliver(nil, cfg, "flaky:home", Delivery{Title: "Digest", Text: "Held news.", Source: "test"}, nil)
			time.Sleep(2 * time.Minute)
			synctest.Wait()
			if len(first.seen()) != 0 {
				t.Fatalf("a held result was tried: %+v", first.seen())
			}
			if err := a.Close(); err != nil {
				t.Fatal(err)
			}
			second := &place{}
			b, _ := runnerOn(t, dir, places{flaky: second, refusing: &place{}})
			b.Start(t.Context())
			time.Sleep(time.Second)
			synctest.Wait()
			if got := second.seen(); len(got) != 1 || got[0].text != "Held news." {
				t.Fatalf("the held result that the next icebath sent: %+v", got)
			}
			if err := b.Close(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
		})
	})
}

// One run a driver was handed: its id, attempt and text
type drove struct {
	id      string
	attempt int
	text    string
}

// worker is a driver and the feature for two sources: a cut job runs again from the start, and a cut chat run ends with a cut-off notice.
type worker struct {
	// Drive waits until its run is stopped
	hold bool

	mu    sync.Mutex
	drove []drove
	taken []Cut
	ended []Record
}

func (w *worker) Sources() []Source {
	return []Source{{Name: "job", Title: "Job"}, {Name: "chat", Title: "Chat"}}
}

func (w *worker) Drive(ctx context.Context, run *Run) (Reply, error) {
	w.mu.Lock()
	w.drove = append(w.drove, drove{id: run.ID, attempt: run.Attempt, text: run.Text})
	w.mu.Unlock()
	if w.hold {
		<-ctx.Done()
		return Reply{}, nil
	}
	return Reply{Text: "Done."}, nil
}

func (w *worker) Note(context.Context, string, string) error { return nil }
func (w *worker) Idle(string) bool                           { return true }

func (w *worker) TakeUp(_ context.Context, _ *config.Config, cut Cut) Taking {
	if !cut.Stopping {
		w.mu.Lock()
		w.taken = append(w.taken, cut)
		w.mu.Unlock()
	}
	if cut.Record.Source == "chat" {
		return Taking{Way: TakeFail, Why: "The chat got a notice that the reply was cut off."}
	}
	return Taking{Way: TakeRerun, Request: cut.Again()}
}

func (w *worker) Ended(record Record) {
	w.mu.Lock()
	w.ended = append(w.ended, record)
	w.mu.Unlock()
}

func (w *worker) Delivered(string, Sending) {}

func (w *worker) seen() ([]drove, []Cut, []Record) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]drove(nil), w.drove...), append([]Cut(nil), w.taken...), append([]Record(nil), w.ended...)
}

func TestRunsSurviveARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := settingsOf(t)
		a, _ := runnerOn(t, dir, &worker{hold: true})
		job, err := a.Dispatch(t.Context(), Request{Profile: "default", Source: "job", Origin: "nightly", Title: "Nightly", Text: "Do the nightly work."}, nil)
		if err != nil {
			t.Fatal(err)
		}
		chat, err := a.Dispatch(t.Context(), Request{Profile: "default", Source: "chat", Origin: "general", Title: "Reply", Text: "Answer the chat."}, nil)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(6 * time.Second)
		synctest.Wait()
		// Process a dies without a stop: its locks go with it, and none of its runs finish
		die(a)
		w := &worker{}
		b, cfg := runnerOn(t, dir, w)
		b.Start(t.Context())
		synctest.Wait()
		// A second icebath looking at the same moment finds each cut run taken
		other := &worker{}
		c, cfgC := runnerOn(t, dir, other)
		c.takeUp(t.Context(), cfgC)
		time.Sleep(3 * sweep)
		synctest.Wait()
		c.takeUp(t.Context(), cfgC)
		synctest.Wait()
		if drives, cuts, _ := other.seen(); len(drives) != 0 || len(cuts) != 0 {
			t.Fatalf("a second icebath took up a cut run too: %+v, %+v", drives, cuts)
		}
		drives, cuts, ended := w.seen()
		if len(cuts) != 2 {
			t.Fatalf("cut runs asked about: %d, want each of the two once: %+v", len(cuts), cuts)
		}
		if len(drives) != 1 || drives[0].id != job.ID || drives[0].attempt != 2 || drives[0].text != "Do the nightly work." {
			t.Fatalf("runs taken up: %+v, want the job once, as its second attempt, from the start", drives)
		}
		attempts, err := b.Attempts(cfg, Query{Run: job.ID})
		if err != nil {
			t.Fatal(err)
		}
		if len(attempts) != 2 || attempts[0].Number != 2 || attempts[0].Status != AttemptCompleted || attempts[1].Number != 1 ||
			attempts[1].Status != AttemptInterrupted || attempts[1].Progress.IsZero() {
			t.Fatalf("the job's attempts in the ledger: %+v", attempts)
		}
		records := map[string]Record{}
		for _, record := range b.Recent("default") {
			records[record.ID] = record
		}
		if got := records[job.ID]; got.State != Done || got.Attempt != 2 {
			t.Fatalf("the job as kept: %+v", got)
		}
		if got := records[chat.ID]; got.State != Interrupted || got.Reply.Halt != HaltCut ||
			got.Reply.Failure != "The chat got a notice that the reply was cut off." {
			t.Fatalf("the chat run as kept: %+v", got)
		}
		told := map[string]int{}
		for _, record := range ended {
			told[record.ID+":"+record.State]++
		}
		if told[chat.ID+":"+Interrupted] != 1 || told[job.ID+":"+Done] != 1 || len(ended) != 2 {
			t.Fatalf("what the followers heard: %v", told)
		}
		if live := b.Live("default"); len(live) != 0 {
			t.Fatalf("runs still active: %+v", live)
		}
		for _, rn := range []*Runner{b, c, a} {
			if err := rn.Close(); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Minute)
		synctest.Wait()
	})
}

// slow is a driver with a reply that takes a while and shows progress, for a run that ran a program first. The reply ends in the session
// with the id session-a.
type slow struct{}

func (slow) Sources() []Source { return []Source{{Name: "test", Title: "Test"}} }

func (slow) Drive(_ context.Context, run *Run) (Reply, error) {
	time.Sleep(3 * time.Second)
	run.Touch()
	time.Sleep(4 * time.Second)
	return Reply{Session: "session-a", Text: "Finished."}, nil
}

func (slow) Note(context.Context, string, string) error { return nil }
func (slow) Idle(string) bool                           { return true }

func TestLedgerKeepsEveryAttempt(t *testing.T) {
	t.Run("an attempt from its start to its end, read back", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := settingsOf(t)
			sent := &place{}
			rn, cfg := runnerOn(t, dir, slow{}, places{flaky: sent, refusing: &place{}})
			rn.Start(t.Context())
			began := time.Now()
			run, err := rn.Dispatch(t.Context(), Request{Profile: "default", Source: "test", Origin: "o1", Title: "Work", Text: "Work.", Deliver: "flaky:home",
				Occurrence: began.Add(-time.Minute), Prepare: func(ctx context.Context, _ *Run) (string, *Reply, error) {
					exitedIn(ctx, 3)
					return "", nil, nil
				}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			going, err := rn.Attempts(cfg, Query{Run: run.ID})
			if err != nil {
				t.Fatal(err)
			}
			if len(going) != 1 || going[0].Status != AttemptRunning || going[0].Number != 1 || going[0].Kind != KindRun ||
				going[0].Source != "test" || going[0].Origin != "o1" || !going[0].Scheduled.Equal(began.Add(-time.Minute)) ||
				going[0].Started.IsZero() || !going[0].Finished.IsZero() {
				t.Fatalf("the attempt while it runs: %+v", going)
			}
			time.Sleep(6 * time.Second)
			synctest.Wait()
			if beat, _ := rn.Attempts(cfg, Query{Run: run.ID}); len(beat) != 1 || !beat[0].Progress.Equal(began.Add(3*time.Second)) {
				t.Fatalf("the heartbeat: %+v, want the time the run last moved", beat)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
			done, err := rn.Attempts(cfg, Query{Run: run.ID, Kind: KindRun})
			if err != nil {
				t.Fatal(err)
			}
			if len(done) != 1 || done[0].Status != AttemptCompleted || !done[0].Exited || done[0].Exit != 3 ||
				!done[0].Finished.Equal(began.Add(7*time.Second)) || done[0].Outcome != "delivered" || done[0].Session != "session-a" {
				t.Fatalf("the attempt once it ended: %+v", done)
			}
			try, err := rn.Attempts(cfg, Query{Run: run.ID, Kind: KindDelivery})
			if err != nil {
				t.Fatal(err)
			}
			if len(try) != 1 || try[0].Status != AttemptCompleted || try[0].Address != "flaky:home" || try[0].Outcome != "delivered" {
				t.Fatalf("the delivery try for its result: %+v", try)
			}
			if err := rn.Missed(cfg, "test", "o1", "Work", 3, began, "icebath was not running."); err != nil {
				t.Fatal(err)
			}
			all, err := rn.Attempts(cfg, Query{Source: "test", Origin: "o1"})
			if err != nil {
				t.Fatal(err)
			}
			if len(all) != 3 || all[0].Status != AttemptMissed || !strings.Contains(all[0].Error, "3 occurrences missed.") {
				t.Fatalf("every attempt for the origin, newest first: %+v", all)
			}
			page, err := rn.Attempts(cfg, Query{Source: "test", Limit: 1})
			if err != nil {
				t.Fatal(err)
			}
			if len(page) != 1 || page[0].ID != all[0].ID {
				t.Fatalf("the first page: %+v", page)
			}
			rest, err := rn.Attempts(cfg, Query{Source: "test", Before: page[0].Claimed})
			if err != nil {
				t.Fatal(err)
			}
			if len(rest) != 2 {
				t.Fatalf("the page after it: %+v", rest)
			}
			skipped, err := rn.Attempts(cfg, Query{Source: "test", Limit: 1, Offset: 1})
			if err != nil {
				t.Fatal(err)
			}
			if len(skipped) != 1 || skipped[0].ID != all[1].ID {
				t.Fatalf("the second page by offset: %+v, want %+v", skipped, all[1])
			}
			ran, err := rn.Attempts(cfg, Query{Session: "session-a"})
			if err != nil {
				t.Fatal(err)
			}
			if len(ran) != 1 || ran[0].ID != done[0].ID {
				t.Fatalf("the attempts in the session: %+v, want only the run attempt", ran)
			}
			if err := rn.Close(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
		})
	})

	t.Run("pruned by number, then by age", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rn, cfg := runnerOn(t, settingsOf(t))
			if err := cfg.Set(runnerconfig.LedgerKept, 10); err != nil {
				t.Fatal(err)
			}
			for i := range 15 {
				if err := rn.Missed(cfg, "test", "o"+string(rune('a'+i)), "Job", 1, time.Now(), "Missed."); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
			}
			rn.prune(cfg)
			kept, err := rn.Attempts(cfg, Query{})
			if err != nil {
				t.Fatal(err)
			}
			if len(kept) != 10 || kept[0].Origin != "oo" || kept[9].Origin != "of" {
				t.Fatalf("kept after pruning to ten: %d, newest %+v", len(kept), kept)
			}
			if err := cfg.Set(runnerconfig.LedgerAge, time.Hour); err != nil {
				t.Fatal(err)
			}
			time.Sleep(2 * time.Hour)
			if err := rn.Missed(cfg, "test", "new", "Job", 1, time.Now(), "Missed."); err != nil {
				t.Fatal(err)
			}
			rn.prune(cfg)
			if left, err := rn.Attempts(cfg, Query{}); err != nil || len(left) != 1 || left[0].Origin != "new" {
				t.Fatalf("kept after pruning by age: %+v, %v", left, err)
			}
			if err := rn.Close(); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("two icebaths write it at once", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := settingsOf(t)
			x, cfgX := runnerOn(t, dir)
			y, cfgY := runnerOn(t, dir)
			var group sync.WaitGroup
			for _, side := range []struct {
				rn  *Runner
				cfg *config.Config
			}{{x, cfgX}, {y, cfgY}} {
				group.Go(func() {
					for i := range 50 {
						if err := side.rn.Missed(side.cfg, "test", "both", "Job", i+1, time.Now(), "Missed."); err != nil {
							t.Error(err)
						}
					}
				})
			}
			group.Wait()
			all, err := x.Attempts(cfgX, Query{Origin: "both", Limit: 500})
			if err != nil {
				t.Fatal(err)
			}
			owners := map[string]int{}
			for _, attempt := range all {
				owners[attempt.Owner]++
			}
			if len(all) != 100 || owners[x.services.id] != 50 || owners[y.services.id] != 50 {
				t.Fatalf("written by two icebaths at once: %d, by owner %v", len(all), owners)
			}
			for _, rn := range []*Runner{x, y} {
				if err := rn.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	})
}

// The ledger of a profile whose folder lies in a folder whose name holds ?, # or an escape is made, shaped and written in its own file,
// and SQLite makes no file cut short at the first of those characters
func TestALedgerOpensInAFolderOfAnyName(t *testing.T) {
	name := "a#b%20c"
	if runtime.GOOS != "windows" {
		name += "?d"
	}
	parent := t.TempDir()
	folder := filepath.Join(parent, name, "runs")
	db, err := openLedger(folder, ledgerJournal{mode: runnerconfig.JournalWAL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`INSERT INTO deliveries (id, address, payload, state, created_at, updated_at) VALUES ('d-1', 'chat:1', '{}', ` +
		`'waiting', '2026-12-08T00:00:00.000000000Z', '2026-12-08T00:00:00.000000000Z')`)
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, ledgerFile)
	uri, err := sqlitex.URI(path, "mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	own, err := sql.Open("sqlite", uri)
	if err != nil {
		t.Fatal(err)
	}
	defer own.Close()
	var id int64
	if err := own.QueryRow("PRAGMA application_id").Scan(&id); err != nil || id != ledgerApplication {
		t.Fatalf("the ledger at %s has the application id %d, %v; want %d", path, id, err, ledgerApplication)
	}
	var n int
	if err := own.QueryRow("SELECT COUNT(*) FROM deliveries").Scan(&n); err != nil || n != 1 {
		t.Fatalf("the ledger at %s holds %d deliveries, %v; want the one written", path, n, err)
	}
	if _, err := os.Lstat(filepath.Join(parent, "a")); err == nil {
		t.Fatal("SQLite made a file named as the folder cut short at #")
	}
}

// writtenLedger opens the ledger in the folder with the journal named, as the default, and writes one waiting delivery with the id into it.
// The ledger stays open until the test closes it or ends
func writtenLedger(t *testing.T, folder, journal, id string) *sql.DB {
	t.Helper()
	db, err := openLedger(folder, ledgerJournal{mode: journal})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	written(t, db, id)
	return db
}

// written writes one waiting delivery with the id into the open ledger
func written(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO deliveries (id, address, payload, state, created_at, updated_at) VALUES (?, 'chat:1', '{}', 'waiting', `+
		`'2026-12-08T00:00:00.000000000Z', '2026-12-08T00:00:00.000000000Z')`, id)
	if err != nil {
		t.Fatal(err)
	}
}

// logBeside reports whether a write-ahead log file lies beside the ledger at the path
func logBeside(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path + "-wal")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// journalOf returns the journal that the header of the ledger file at the path names. Its write and read versions, bytes 18 and 19, are 1
// for a rollback journal and 2 for a write-ahead log
func journalOf(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 20 {
		t.Fatalf("the ledger at %s holds %d bytes, too few for a header", path, len(data))
	}
	switch {
	case data[18] == 1 && data[19] == 1:
		return runnerconfig.JournalDelete
	case data[18] == 2 && data[19] == 2:
		return runnerconfig.JournalWAL
	}
	return fmt.Sprintf("versions %d and %d", data[18], data[19])
}

// countOf returns the deliveries that the ledger holds
func countOf(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM deliveries").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// modeOf returns the journal mode that SQLite reports for the open ledger
func modeOf(t *testing.T, db *sql.DB) string {
	t.Helper()
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	return strings.ToLower(mode)
}

func TestTheLedgerKeepsTheJournalItsSettingNames(t *testing.T) {
	t.Run("delete leaves no -wal file beside the ledger", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rn, cfg := runnerOn(t, settingsOf(t))
			if got := cfg.GetString(runnerconfig.LedgerJournal); got != runnerconfig.JournalWAL {
				t.Fatalf("the ledger journal is %q unless it is set, want %q", got, runnerconfig.JournalWAL)
			}
			if err := cfg.Set(runnerconfig.LedgerJournal, runnerconfig.JournalDelete); err != nil {
				t.Fatal(err)
			}
			for i := range 3 {
				if err := rn.Missed(cfg, "test", "o"+string(rune('a'+i)), "Job", 1, time.Now(), "Missed."); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(rn.folder("default"), ledgerFile)
			if logBeside(t, path) {
				t.Fatalf("a write-ahead log lies beside the ledger at %s while the settings name a rollback journal", path)
			}
			if got := journalOf(t, path); got != runnerconfig.JournalDelete {
				t.Fatalf("the header of the ledger at %s names the journal %s, want %s", path, got, runnerconfig.JournalDelete)
			}
			if kept, err := rn.Attempts(cfg, Query{}); err != nil || len(kept) != 3 {
				t.Fatalf("the ledger kept %d attempts, %v; want the three written", len(kept), err)
			}
			if err := rn.Close(); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("a ledger with a write-ahead log drops it when it opens with delete, and takes it again with wal", func(t *testing.T) {
		folder := filepath.Join(t.TempDir(), "runs")
		path := filepath.Join(folder, ledgerFile)
		logged := writtenLedger(t, folder, runnerconfig.JournalWAL, "d-1")
		if !logBeside(t, path) || journalOf(t, path) != runnerconfig.JournalWAL || modeOf(t, logged) != runnerconfig.JournalWAL {
			t.Fatalf("the ledger opened with wal at %s keeps no write-ahead log", path)
		}
		if err := logged.Close(); err != nil {
			t.Fatal(err)
		}
		plain := writtenLedger(t, folder, runnerconfig.JournalDelete, "d-2")
		if logBeside(t, path) {
			t.Fatalf("a write-ahead log lies beside the ledger at %s after it opened with delete", path)
		}
		if got, mode := journalOf(t, path), modeOf(t, plain); got != runnerconfig.JournalDelete || mode != runnerconfig.JournalDelete {
			t.Fatalf("the ledger opened with delete has the header journal %s and the mode %s, want %s for both", got, mode,
				runnerconfig.JournalDelete)
		}
		if n := countOf(t, plain); n != 2 {
			t.Fatalf("the ledger holds %d deliveries after the switch, want the one written with the log and the one after", n)
		}
		if err := plain.Close(); err != nil {
			t.Fatal(err)
		}
		again := writtenLedger(t, folder, runnerconfig.JournalWAL, "d-3")
		if !logBeside(t, path) || journalOf(t, path) != runnerconfig.JournalWAL || modeOf(t, again) != runnerconfig.JournalWAL {
			t.Fatalf("the ledger opened with wal again at %s keeps no write-ahead log", path)
		}
		if n := countOf(t, again); n != 3 {
			t.Fatalf("the ledger holds %d deliveries, want the three written", n)
		}
	})

	t.Run("a ledger another icebath has open keeps its write-ahead log, opens, and drops the log once it opens alone", func(t *testing.T) {
		folder := filepath.Join(t.TempDir(), "runs")
		path := filepath.Join(folder, ledgerFile)
		held := writtenLedger(t, folder, runnerconfig.JournalWAL, "d-1")
		other := writtenLedger(t, folder, runnerconfig.JournalDelete, "d-2")
		if !logBeside(t, path) || modeOf(t, other) != runnerconfig.JournalWAL || journalOf(t, path) != runnerconfig.JournalWAL {
			t.Fatalf("the ledger at %s left its write-ahead log while another connection had it open", path)
		}
		if n := countOf(t, held); n != 2 {
			t.Fatalf("the connection that held the ledger reads %d deliveries, want both written", n)
		}
		for _, db := range []*sql.DB{held, other} {
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}
		alone := writtenLedger(t, folder, runnerconfig.JournalDelete, "d-3")
		if logBeside(t, path) || journalOf(t, path) != runnerconfig.JournalDelete || modeOf(t, alone) != runnerconfig.JournalDelete {
			t.Fatalf("the ledger at %s keeps a write-ahead log after it opened with delete and no other connection", path)
		}
		if n := countOf(t, alone); n != 3 {
			t.Fatalf("the ledger holds %d deliveries, want the three written", n)
		}
	})
}

// A write-ahead log never starts on a folder shared with a virtual machine, nor on a network file system unless the user chose one, and a
// ledger that has one there keeps it until the user picks a rollback journal
func TestTheLedgerJournalFollowsItsFileSystem(t *testing.T) {
	wal, rollback := runnerconfig.JournalWAL, runnerconfig.JournalDelete
	for _, c := range []struct {
		name string
		// kind is the file system the ledger is on, from is the journal the ledger has, and journal is the one the settings name
		kind, from string
		journal    ledgerJournal
		want       string
	}{
		{"a folder shared with a virtual machine keeps a rollback journal", "virtiofs", rollback, ledgerJournal{mode: wal}, rollback},
		{"a 9p folder keeps a rollback journal though the user chose a write-ahead log", "9p2000.l", rollback,
			ledgerJournal{mode: wal, chosen: true}, rollback},
		{"a network file system keeps a rollback journal by default", "nfs4", rollback, ledgerJournal{mode: wal}, rollback},
		{"a network file system takes the write-ahead log the user chose", "cifs", rollback, ledgerJournal{mode: wal, chosen: true}, wal},
		{"a write-ahead log on a folder shared with a virtual machine stays", "virtiofs", wal, ledgerJournal{mode: wal}, wal},
		{"a write-ahead log on a network file system stays", "sshfs", wal, ledgerJournal{mode: wal}, wal},
		{"a write-ahead log on a folder shared with a virtual machine goes once the user picks delete", "virtiofs", wal,
			ledgerJournal{mode: rollback, chosen: true}, rollback},
		{"a file system of this computer takes the write-ahead log", "ext4", rollback, ledgerJournal{mode: wal}, wal},
		{"a value that names no journal is a write-ahead log", "", rollback, ledgerJournal{mode: "truncate", chosen: true}, wal},
	} {
		t.Run(c.name, func(t *testing.T) {
			folder := filepath.Join(t.TempDir(), "runs")
			path := filepath.Join(folder, ledgerFile)
			db := writtenLedger(t, folder, c.from, "d-1")
			setJournal(t.Context(), db, path, c.kind, c.journal)
			written(t, db, "d-2")
			if got := modeOf(t, db); got != c.want {
				t.Fatalf("the ledger on %q that had the journal %s takes %s for %+v, want %s", c.kind, c.from, got, c.journal, c.want)
			}
			if got := journalOf(t, path); got != c.want {
				t.Fatalf("the header of the ledger names the journal %s, want %s", got, c.want)
			}
			if beside := logBeside(t, path); beside != (c.want == wal) {
				t.Fatalf("a write-ahead log beside the ledger: %v, want %v", beside, c.want == wal)
			}
			if n := countOf(t, db); n != 2 {
				t.Fatalf("the ledger holds %d deliveries, want the two written", n)
			}
		})
	}
}
