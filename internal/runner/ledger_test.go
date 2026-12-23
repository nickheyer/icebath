package runner

import (
	"context"
	"database/sql"
	"encoding/json"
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	runnerconfig "github.com/lotekrelay/icebath/v2/internal/runner/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// settingsOf returns a temporary settings directory for the test.
func settingsOf(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	return dir
}

// runnerOn creates an unstarted runner on dir with the default profile selected.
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

// die simulates an abrupt process exit by releasing all runner locks without cleanup.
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

// seenTry records a single delivery attempt received by place.
type seenTry struct {
	at             time.Time
	rest, id, text string
}

// place is a mock delivery target that records attempts and optionally returns errors from fail.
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

// places provides flaky and permanently failing delivery targets for tests.
type places struct {
	flaky, refusing *place
}

func (places) Sources() []Source { return nil }

func (p places) Targets(*config.Config) []Target {
	return []Target{{Kind: "flaky", Deliver: p.flaky.deliver}, {Kind: "refusing", Deliver: p.refusing.deliver}}
}

func unreachable(int) error { return errors.New("The chat app is down.") }

// offering provides the given delivery targets and no run sources.
type offering []Target

func (offering) Sources() []Source { return nil }

func (o offering) Targets(*config.Config) []Target { return o }

func TestDestinationsListEveryAddressAPersonCanPick(t *testing.T) {
	homeless := errors.New("No home chat is set.")
	rn, cfg := runnerOn(t, settingsOf(t), offering{
		{Kind: "chatapp", Title: "Chat App", About: "Send to a chat", Home: true,
			Check: func(_ *config.Config, rest string) error {
				if rest == "" {
					return homeless
				}
				return nil
			},
			Ready: func(*config.Config) string { return "Chat App is not connected." },
			Places: func(context.Context, *config.Config) []Place {
				return []Place{{Rest: "100", Title: "Team", Home: true}, {Rest: "200:7"}}
			}},
		{Kind: "room", Title: "Room", About: "A local room", Rest: "room id"},
		{Kind: "inbox"},
	})
	got := rn.Destinations(t.Context(), cfg)
	want := []Destination{
		{Address: FromOrigin, Title: "Origin", About: "The session where it was created"},
		{Address: Local, Title: "Nowhere", About: "Saved with run history, not sent"},
		{Address: All, Title: "Every home chat", About: "Each delivery target that has a home chat set",
			Unready: "No delivery target has a home chat set."},
		{Address: "chatapp", Title: "Chat App", About: "Send to a chat", Group: "Places", Unready: "Chat App is not connected."},
		{Address: "room:", Title: "Room", About: "A local room", Group: "Places"},
		{Address: "inbox", Title: "inbox", Group: "Places"},
		{Address: "chatapp:100", Title: "Team", About: "100", Group: "Chat App", Home: true},
		{Address: "chatapp:200:7", Title: "200:7", About: "200:7", Group: "Chat App"},
	}
	if len(got) != len(want) {
		t.Fatalf("Destinations() = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Destinations()[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	// Every listed address that needs nothing typed after it is one Check accepts, apart from the two it refuses for a missing home.
	for _, each := range got {
		err := rn.Check(cfg, each.Address)
		refused := each.Address == All || each.Address == "chatapp" || strings.HasSuffix(each.Address, ":")
		if (err != nil) != refused {
			t.Errorf("Check(%q) = %v, want refused=%v", each.Address, err, refused)
		}
	}
}

func TestResultsWaitOnDiskThroughAStop(t *testing.T) {
	t.Run("queued retry resumes in next process once at scheduled time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := settingsOf(t)
			first := &place{fail: unreachable}
			refused := &place{fail: func(int) error { return Permanent(errors.New("No such chat.")) }}
			a, cfg := runnerOn(t, dir, places{flaky: first, refusing: refused})
			a.Start(t.Context())
			began := time.Now()
			a.Deliver(nil, cfg, "flaky:home,refusing:nowhere", Delivery{Title: "Digest", Text: "The news.", Source: "test"}, nil)
			synctest.Wait()
			if len(first.seen()) != 1 || len(refused.seen()) != 1 {
				t.Fatalf("first tries: %d and %d, want 1 each", len(first.seen()), len(refused.seen()))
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
				t.Fatalf("retried prematurely: %+v", got)
			}
			time.Sleep(2 * time.Second)
			synctest.Wait()
			got := second.seen()
			if len(got) != 1 || got[0].rest != "home" || got[0].text != "The news." || got[0].id != first.seen()[0].id {
				t.Fatalf("next process retries: %+v, want single try to home with id %s", got, first.seen()[0].id)
			}
			if !got[0].at.Equal(began.Add(30 * time.Second)) {
				t.Fatalf("retried at %v, want 30s after first try at %v", got[0].at, began)
			}
			time.Sleep(10 * time.Minute)
			synctest.Wait()
			if len(second.seen()) != 1 || len(refusedAgain.seen()) != 0 {
				t.Fatalf("post-delivery counts: %d delivered, %d permanently failed; want 1 and 0", len(second.seen()), len(refusedAgain.seen()))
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
				t.Fatalf("delivered row = %+v", home)
			}
			if nowhere := states["refusing:nowhere"]; nowhere.State != DeliveryFailed || nowhere.Tries != 1 ||
				!strings.Contains(nowhere.Err, "No such chat.") {
				t.Fatalf("failed row = %+v", nowhere)
			}
			tries, err := b.Attempts(cfgB, Query{Kind: KindDelivery})
			if err != nil {
				t.Fatal(err)
			}
			if len(tries) != 3 || tries[0].Status != AttemptCompleted || tries[0].Number != 2 || tries[0].Address != "flaky:home" {
				t.Fatalf("ledger attempts = %+v", tries)
			}
			if err := b.Close(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
		})
	})

	t.Run("paused delivery waits on disk and sends after pause clears", func(t *testing.T) {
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
				t.Fatalf("paused delivery attempted: %+v", first.seen())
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
				t.Fatalf("resumed deliveries = %+v", got)
			}
			if err := b.Close(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
		})
	})
}

// drove records a single run passed to the mock worker Driver.
type drove struct {
	id      string
	attempt int
	text    string
}

// worker mocks a Driver and Recoverer for job (rerun) and chat (fail) sources.
type worker struct {
	// hold blocks Drive until the run context is canceled.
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
		// Process a exits abruptly: locks are released and runs remain incomplete.
		die(a)
		w := &worker{}
		b, cfg := runnerOn(t, dir, w)
		b.Start(t.Context())
		synctest.Wait()
		// A concurrent runner process should not claim already-recovered runs.
		other := &worker{}
		c, cfgC := runnerOn(t, dir, other)
		c.takeUp(t.Context(), cfgC)
		time.Sleep(3 * sweep)
		synctest.Wait()
		c.takeUp(t.Context(), cfgC)
		synctest.Wait()
		if drives, cuts, _ := other.seen(); len(drives) != 0 || len(cuts) != 0 {
			t.Fatalf("concurrent runner claimed cut runs: %+v, %+v", drives, cuts)
		}
		drives, cuts, ended := w.seen()
		if len(cuts) != 2 {
			t.Fatalf("TakeUp calls = %d, want 2: %+v", len(cuts), cuts)
		}
		if len(drives) != 1 || drives[0].id != job.ID || drives[0].attempt != 2 || drives[0].text != "Do the nightly work." {
			t.Fatalf("recovered drives = %+v, want job attempt 2", drives)
		}
		attempts, err := b.Attempts(cfg, Query{Run: job.ID})
		if err != nil {
			t.Fatal(err)
		}
		if len(attempts) != 2 || attempts[0].Number != 2 || attempts[0].Status != AttemptCompleted || attempts[1].Number != 1 ||
			attempts[1].Status != AttemptInterrupted || attempts[1].Progress.IsZero() {
			t.Fatalf("job attempts = %+v", attempts)
		}
		records := map[string]Record{}
		for _, record := range b.Recent("default") {
			records[record.ID] = record
		}
		if got := records[job.ID]; got.State != Done || got.Attempt != 2 {
			t.Fatalf("job record = %+v", got)
		}
		if got := records[chat.ID]; got.State != Interrupted || got.Reply.Halt != HaltCut ||
			got.Reply.Failure != "The chat got a notice that the reply was cut off." {
			t.Fatalf("chat record = %+v", got)
		}
		told := map[string]int{}
		for _, record := range ended {
			told[record.ID+":"+record.State]++
		}
		if told[chat.ID+":"+Interrupted] != 1 || told[job.ID+":"+Done] != 1 || len(ended) != 2 {
			t.Fatalf("follower notifications = %v", told)
		}
		if live := b.Live("default"); len(live) != 0 {
			t.Fatalf("unexpected live runs: %+v", live)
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

func TestListingLiveRunsPreservesUnsettledReceipt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := settingsOf(t)
		a, _ := runnerOn(t, dir, &worker{hold: true})
		run, err := a.Dispatch(t.Context(), Request{Profile: "default", Source: "job", Origin: "nightly", Title: "Nightly",
			Text: "Do the nightly work.", Deliver: "flaky:home"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(6 * time.Second)
		synctest.Wait()
		// Simulate process exit right after saving the ended receipt, before ledger settlement, delivery queueing, or live file cleanup.
		receipt := a.Record(run)
		receipt.State, receipt.Ended, receipt.PID = Done, time.Now(), 0
		receipt.Reply = Reply{Session: "session-done", Text: "Finished."}
		data, err := json.Marshal(receipt)
		if err != nil {
			t.Fatal(err)
		}
		if err := fsx.Write(a.endedPath("default", run.ID), data, 0o600); err != nil {
			t.Fatal(err)
		}
		die(a)
		w := &worker{}
		dest := &place{}
		b, cfg := runnerOn(t, dir, w, places{flaky: dest, refusing: &place{}})
		// Read-only live listings before recovery must not remove the live marker that receipted() settles.
		if live := b.Live("default"); len(live) != 0 {
			t.Fatalf("unexpected live runs for receipted run: %+v", live)
		}
		if !fsx.IsFile(b.livePath("default", run.ID, recordExt)) {
			t.Fatal("Live listing removed unsettled live record before recovery")
		}
		b.Start(t.Context())
		synctest.Wait()
		time.Sleep(3 * sweep)
		synctest.Wait()
		if fsx.Exists(b.livePath("default", run.ID, recordExt)) {
			t.Fatal("live record remained after receipted settlement")
		}
		attempts, err := b.Attempts(cfg, Query{Run: run.ID, Kind: KindRun})
		if err != nil {
			t.Fatal(err)
		}
		if len(attempts) != 1 || attempts[0].Status != AttemptCompleted || attempts[0].Session != "session-done" {
			t.Fatalf("settled run attempt = %+v", attempts)
		}
		if sent := dest.seen(); len(sent) != 1 || sent[0].rest != "home" || sent[0].text != "Finished." {
			t.Fatalf("settled run deliveries = %+v", sent)
		}
		if drives, cuts, ended := w.seen(); len(drives) != 0 || len(cuts) != 0 || len(ended) != 1 || ended[0].ID != run.ID ||
			ended[0].State != Done {
			t.Fatalf("settled run callbacks: drives=%+v cuts=%+v ended=%+v", drives, cuts, ended)
		}
		for _, rn := range []*Runner{b, a} {
			if err := rn.Close(); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Minute)
		synctest.Wait()
	})
}

// slow is a mock Driver that records progress in Drive before returning session-a.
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
				t.Fatalf("active attempt = %+v", going)
			}
			time.Sleep(6 * time.Second)
			synctest.Wait()
			if beat, _ := rn.Attempts(cfg, Query{Run: run.ID}); len(beat) != 1 || !beat[0].Progress.Equal(began.Add(3*time.Second)) {
				t.Fatalf("heartbeat = %+v, want progress at 3s", beat)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
			done, err := rn.Attempts(cfg, Query{Run: run.ID, Kind: KindRun})
			if err != nil {
				t.Fatal(err)
			}
			if len(done) != 1 || done[0].Status != AttemptCompleted || !done[0].Exited || done[0].Exit != 3 ||
				!done[0].Finished.Equal(began.Add(7*time.Second)) || done[0].Outcome != "delivered" || done[0].Session != "session-a" {
				t.Fatalf("completed attempt = %+v", done)
			}
			try, err := rn.Attempts(cfg, Query{Run: run.ID, Kind: KindDelivery})
			if err != nil {
				t.Fatal(err)
			}
			if len(try) != 1 || try[0].Status != AttemptCompleted || try[0].Address != "flaky:home" || try[0].Outcome != "delivered" {
				t.Fatalf("delivery attempt = %+v", try)
			}
			if err := rn.Missed(cfg, "test", "o1", "Work", 3, began, "icebath was not running."); err != nil {
				t.Fatal(err)
			}
			all, err := rn.Attempts(cfg, Query{Source: "test", Origin: "o1"})
			if err != nil {
				t.Fatal(err)
			}
			if len(all) != 3 || all[0].Status != AttemptMissed || !strings.Contains(all[0].Error, "3 occurrences missed.") {
				t.Fatalf("all origin attempts = %+v", all)
			}
			page, err := rn.Attempts(cfg, Query{Source: "test", Limit: 1})
			if err != nil {
				t.Fatal(err)
			}
			if len(page) != 1 || page[0].ID != all[0].ID {
				t.Fatalf("first page = %+v", page)
			}
			rest, err := rn.Attempts(cfg, Query{Source: "test", Before: page[0].Claimed})
			if err != nil {
				t.Fatal(err)
			}
			if len(rest) != 2 {
				t.Fatalf("next page = %+v", rest)
			}
			skipped, err := rn.Attempts(cfg, Query{Source: "test", Limit: 1, Offset: 1})
			if err != nil {
				t.Fatal(err)
			}
			if len(skipped) != 1 || skipped[0].ID != all[1].ID {
				t.Fatalf("offset page = %+v, want %+v", skipped, all[1])
			}
			ran, err := rn.Attempts(cfg, Query{Session: "session-a"})
			if err != nil {
				t.Fatal(err)
			}
			if len(ran) != 1 || ran[0].ID != done[0].ID {
				t.Fatalf("session attempts = %+v, want only run attempt", ran)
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
			if len(all) != 100 || owners[x.services.known()] != 50 || owners[y.services.known()] != 50 {
				t.Fatalf("concurrent ledger writes = %d, owners %v", len(all), owners)
			}
			for _, rn := range []*Runner{x, y} {
				if err := rn.Close(); err != nil {
					t.Fatal(err)
				}
			}
		})
	})
}

// TestALedgerOpensInAFolderOfAnyName verifies SQLite URI escaping when the ledger path contains #, ?, or percent-encoded characters.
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
		t.Fatalf("ledger %s application_id = %d, %v; want %d", path, id, err, ledgerApplication)
	}
	var n int
	if err := own.QueryRow("SELECT COUNT(*) FROM deliveries").Scan(&n); err != nil || n != 1 {
		t.Fatalf("ledger %s delivery count = %d, %v; want 1", path, n, err)
	}
	if _, err := os.Lstat(filepath.Join(parent, "a")); err == nil {
		t.Fatal("SQLite truncated the directory path at #")
	}
}

// writtenLedger opens a ledger with the given journal mode and inserts one waiting delivery.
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

// written inserts one waiting delivery with id into db.
func written(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO deliveries (id, address, payload, state, created_at, updated_at) VALUES (?, 'chat:1', '{}', 'waiting', `+
		`'2026-12-08T00:00:00.000000000Z', '2026-12-08T00:00:00.000000000Z')`, id)
	if err != nil {
		t.Fatal(err)
	}
}

// logBeside reports whether a -wal sidecar file exists next to path.
func logBeside(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Stat(path + "-wal")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// journalOf reads the SQLite header format version bytes (18 and 19) to report delete vs wal journal mode.
func journalOf(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 20 {
		t.Fatalf("ledger %s size = %d bytes, too small for header", path, len(data))
	}
	switch {
	case data[18] == 1 && data[19] == 1:
		return runnerconfig.JournalDelete
	case data[18] == 2 && data[19] == 2:
		return runnerconfig.JournalWAL
	}
	return fmt.Sprintf("versions %d and %d", data[18], data[19])
}

// countOf returns the number of rows in the deliveries table.
func countOf(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM deliveries").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// modeOf returns the active SQLite PRAGMA journal_mode in lowercase.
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
				t.Fatalf("default ledger journal = %q, want %q", got, runnerconfig.JournalWAL)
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
				t.Fatalf("unexpected -wal file next to %s when configured for delete mode", path)
			}
			if got := journalOf(t, path); got != runnerconfig.JournalDelete {
				t.Fatalf("ledger %s header journal = %s, want %s", path, got, runnerconfig.JournalDelete)
			}
			if kept, err := rn.Attempts(cfg, Query{}); err != nil || len(kept) != 3 {
				t.Fatalf("ledger attempts = %d, %v; want 3", len(kept), err)
			}
			if err := rn.Close(); err != nil {
				t.Fatal(err)
			}
		})
	})

	t.Run("wal ledger drops sidecar when opened with delete and restores it with wal", func(t *testing.T) {
		folder := filepath.Join(t.TempDir(), "runs")
		path := filepath.Join(folder, ledgerFile)
		logged := writtenLedger(t, folder, runnerconfig.JournalWAL, "d-1")
		if !logBeside(t, path) || journalOf(t, path) != runnerconfig.JournalWAL || modeOf(t, logged) != runnerconfig.JournalWAL {
			t.Fatalf("ledger %s did not initialize in wal mode", path)
		}
		if err := logged.Close(); err != nil {
			t.Fatal(err)
		}
		plain := writtenLedger(t, folder, runnerconfig.JournalDelete, "d-2")
		if logBeside(t, path) {
			t.Fatalf("unexpected -wal file next to %s after switching to delete", path)
		}
		if got, mode := journalOf(t, path), modeOf(t, plain); got != runnerconfig.JournalDelete || mode != runnerconfig.JournalDelete {
			t.Fatalf("ledger header = %s, mode = %s; want %s for both", got, mode, runnerconfig.JournalDelete)
		}
		if n := countOf(t, plain); n != 2 {
			t.Fatalf("delivery count = %d after switch, want 2", n)
		}
		if err := plain.Close(); err != nil {
			t.Fatal(err)
		}
		again := writtenLedger(t, folder, runnerconfig.JournalWAL, "d-3")
		if !logBeside(t, path) || journalOf(t, path) != runnerconfig.JournalWAL || modeOf(t, again) != runnerconfig.JournalWAL {
			t.Fatalf("ledger %s did not switch back to wal mode", path)
		}
		if n := countOf(t, again); n != 3 {
			t.Fatalf("delivery count = %d, want 3", n)
		}
	})

	t.Run("wal ledger keeps wal while shared and switches to delete once opened exclusively", func(t *testing.T) {
		folder := filepath.Join(t.TempDir(), "runs")
		path := filepath.Join(folder, ledgerFile)
		held := writtenLedger(t, folder, runnerconfig.JournalWAL, "d-1")
		other := writtenLedger(t, folder, runnerconfig.JournalDelete, "d-2")
		if !logBeside(t, path) || modeOf(t, other) != runnerconfig.JournalWAL || journalOf(t, path) != runnerconfig.JournalWAL {
			t.Fatalf("ledger %s switched out of wal while another connection held it open", path)
		}
		if n := countOf(t, held); n != 2 {
			t.Fatalf("delivery count = %d, want 2", n)
		}
		for _, db := range []*sql.DB{held, other} {
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
		}
		alone := writtenLedger(t, folder, runnerconfig.JournalDelete, "d-3")
		if logBeside(t, path) || journalOf(t, path) != runnerconfig.JournalDelete || modeOf(t, alone) != runnerconfig.JournalDelete {
			t.Fatalf("ledger %s remained in wal after opening exclusively with delete", path)
		}
		if n := countOf(t, alone); n != 3 {
			t.Fatalf("delivery count = %d, want 3", n)
		}
	})
}

// TestTheLedgerJournalFollowsItsFileSystem verifies WAL restrictions on VM shared folders and network file systems.
func TestTheLedgerJournalFollowsItsFileSystem(t *testing.T) {
	wal, rollback := runnerconfig.JournalWAL, runnerconfig.JournalDelete
	for _, c := range []struct {
		name       string
		kind, from string
		journal    ledgerJournal
		want       string
	}{
		{"VM shared folder defaults to rollback journal", "virtiofs", rollback, ledgerJournal{mode: wal}, rollback},
		{"9p shared folder enforces rollback journal even when WAL is configured", "9p2000.l", rollback,
			ledgerJournal{mode: wal, chosen: true}, rollback},
		{"network filesystem defaults to rollback journal", "nfs4", rollback, ledgerJournal{mode: wal}, rollback},
		{"network filesystem honors explicit WAL choice", "cifs", rollback, ledgerJournal{mode: wal, chosen: true}, wal},
		{"existing WAL on VM shared folder is preserved until delete is selected", "virtiofs", wal, ledgerJournal{mode: wal}, wal},
		{"existing WAL on network filesystem is preserved", "sshfs", wal, ledgerJournal{mode: wal}, wal},
		{"existing WAL on VM shared folder switches when delete is selected", "virtiofs", wal,
			ledgerJournal{mode: rollback, chosen: true}, rollback},
		{"local filesystem uses WAL", "ext4", rollback, ledgerJournal{mode: wal}, wal},
		{"unknown journal setting falls back to WAL", "", rollback, ledgerJournal{mode: "truncate", chosen: true}, wal},
	} {
		t.Run(c.name, func(t *testing.T) {
			folder := filepath.Join(t.TempDir(), "runs")
			path := filepath.Join(folder, ledgerFile)
			db := writtenLedger(t, folder, c.from, "d-1")
			setJournal(t.Context(), db, path, c.kind, c.journal)
			written(t, db, "d-2")
			if got := modeOf(t, db); got != c.want {
				t.Fatalf("journal mode on %q from %s with %+v = %s, want %s", c.kind, c.from, c.journal, got, c.want)
			}
			if got := journalOf(t, path); got != c.want {
				t.Fatalf("ledger header journal = %s, want %s", got, c.want)
			}
			if beside := logBeside(t, path); beside != (c.want == wal) {
				t.Fatalf("-wal file present = %v, want %v", beside, c.want == wal)
			}
			if n := countOf(t, db); n != 2 {
				t.Fatalf("delivery count = %d, want 2", n)
			}
		})
	}
}
