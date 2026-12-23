package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webhooksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

type fakeScheduler struct {
	mu    sync.Mutex
	took  map[string]bool
	fired int
}

func (*fakeScheduler) Sources() []runner.Source { return nil }

func (*fakeScheduler) Jobs(context.Context, *config.Config) ([]runner.Job, error) { return nil, nil }

func (*fakeScheduler) Job(context.Context, *config.Config, string) (runner.Job, error) {
	return runner.Job{}, nil
}

func (*fakeScheduler) Fire(context.Context, *config.Config, string, string) error { return nil }

func (f *fakeScheduler) Event(_ context.Context, _ *config.Config, _, _, _ string) error {
	f.mu.Lock()
	f.fired++
	f.mu.Unlock()
	return nil
}

func (f *fakeScheduler) Took(_ context.Context, _ *config.Config, ref, key string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.took[ref+"\x00"+key], nil
}

func (f *fakeScheduler) firedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fired
}

func admitHeld(t *testing.T, cfg *config.Config, hookName, id string) string {
	t.Helper()
	j := journalOf(cfg)
	entry, _, err := j.admit(t.Context(), Received{ID: id, Hook: hookName, Event: "push", At: time.Now(), Code: http.StatusAccepted}, 30)
	if err != nil {
		t.Fatal(err)
	}
	j.update(t.Context(), entry, func(r *Received) { r.Status, r.Reason = statusHeld, heldReason })
	return entry
}

func writeHeldFile(t *testing.T, path string, ev heldEvent) {
	t.Helper()
	data, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsx.Write(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestUnreadableHeldFileDoesNotBlockOtherEventsOrSpamWarnings verifies that an unreadable *.json entry does not block valid held events,
// warns once per distinct error text, reports via Unread, and clears once removed.
func TestUnreadableHeldFileDoesNotBlockOtherEventsOrSpamWarnings(t *testing.T) {
	var logBuf syncBuffer
	origLogger := log.Logger
	log.Logger = zerolog.New(&logBuf)
	t.Cleanup(func() { log.Logger = origLogger })

	cfg, host, s := testService(t)
	drv := newFakeDriver()
	host.Register(drv)
	ctx := t.Context()

	hook := &Hook{Name: "build", Unsigned: true}
	saveHook(t, cfg, hook)

	entry := admitHeld(t, cfg, hook.Name, "valid-1")
	if err := s.hold(cfg, hook, http.Header{}, []byte(`{"ok":true}`), "valid-1", entry); err != nil {
		t.Fatal(err)
	}

	badPath := filepath.Join(heldFolder(cfg), "stuck.json")
	if err := os.MkdirAll(badPath, 0o755); err != nil {
		t.Fatal(err)
	}

	const warnText = "Held webhook event could not be read"

	// First replay processes the valid event, keeps the unreadable directory, and logs once.
	s.runHeldOf(ctx, cfg)
	drv.wait(t)

	got, found := journalOf(cfg).find(entry)
	if !found || got.Status != statusAccepted || got.Run == "" {
		t.Fatalf("valid held event journal = %+v (found=%v), want accepted with run ID", got, found)
	}
	if fsx.Exists(filepath.Join(heldFolder(cfg), entry+".json")) || fsx.Exists(filepath.Join(heldFolder(cfg), entry+".json"+takingExt)) {
		t.Error("valid held event file still exists after replay")
	}
	if !fsx.IsDir(badPath) {
		t.Error("unreadable directory was removed, want it kept")
	}
	if n := strings.Count(logBuf.String(), warnText); n != 1 {
		t.Fatalf("first replay logged %d warnings, want 1:\n%s", n, logBuf.String())
	}
	if unread, folder := s.Unread(cfg); unread != 1 || folder != heldFolder(cfg) {
		t.Fatalf("Unread() = (%d, %q), want (1, %q)", unread, folder, heldFolder(cfg))
	}

	// Second replay with the same error logs nothing more.
	logBuf.Reset()
	s.runHeldOf(ctx, cfg)
	if got := logBuf.String(); strings.Contains(got, warnText) {
		t.Fatalf("second replay logged warning again:\n%s", got)
	}
	if unread, _ := s.Unread(cfg); unread != 1 {
		t.Fatalf("Unread() after second replay = %d, want 1", unread)
	}

	// Changing the error text at the same path logs the warning again.
	if runtime.GOOS != "windows" {
		if err := os.Remove(badPath); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(badPath, []byte(`{}`), 0o000); err != nil {
			t.Fatal(err)
		}
		// Only run the chmod check when the OS actually refuses reading mode 0000 (skip if running as root).
		if _, err := os.ReadFile(badPath); err != nil {
			logBuf.Reset()
			s.runHeldOf(ctx, cfg)
			if n := strings.Count(logBuf.String(), warnText); n != 1 {
				t.Fatalf("replay after switching to permission error logged %d warnings, want 1:\n%s", n, logBuf.String())
			}
			_ = os.Chmod(badPath, 0o600)
			if err := os.Remove(badPath); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(badPath, 0o755); err != nil {
				t.Fatal(err)
			}
			logBuf.Reset()
			s.runHeldOf(ctx, cfg)
			if n := strings.Count(logBuf.String(), warnText); n != 1 {
				t.Fatalf("replay after switching back to directory logged %d warnings, want 1:\n%s", n, logBuf.String())
			}
		} else {
			_ = os.Chmod(badPath, 0o600)
		}
	}

	// Removing the unreadable path lets the next replay clear the unread record.
	if err := os.RemoveAll(badPath); err != nil {
		t.Fatal(err)
	}
	s.runHeldOf(ctx, cfg)
	if unread, _ := s.Unread(cfg); unread != 0 {
		t.Fatalf("Unread() after removing directory = %d, want 0", unread)
	}
}

// TestHeldReplayDeduplicatesInterruptedDispatches verifies that interrupted replays do not dispatch or fire an event a second time when
// the journal, run ledger, or job scheduler already recorded it, while genuinely unstarted or unjournaled events still dispatch once.
func TestHeldReplayDeduplicatesInterruptedDispatches(t *testing.T) {
	cfg, host, s := testService(t)
	if err := cfg.Set(webhooksconfig.Enabled, true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(webhooksconfig.Address, "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.release() })

	drv := newFakeDriver()
	sched := &fakeScheduler{took: map[string]bool{}}
	host.Register(drv)
	host.Register(sched)
	ctx := t.Context()

	buildHook := &Hook{Name: "build", Unsigned: true}
	cronHook := &Hook{Name: "cron-hook", Unsigned: true, CronJob: "nightly"}
	saveHook(t, cfg, buildHook)
	saveHook(t, cfg, cronHook)

	// 1. Orphaned .taking file when the journal entry already records the run: removed without starting a second run.
	e1 := admitHeld(t, cfg, buildHook.Name, "id-1")
	if err := s.hold(cfg, buildHook, http.Header{}, []byte(`{"n":1}`), "id-1", e1); err != nil {
		t.Fatal(err)
	}
	savedPath := filepath.Join(heldFolder(cfg), e1+".json")
	savedRaw, err := os.ReadFile(savedPath)
	if err != nil {
		t.Fatal(err)
	}
	s.keep(ctx)
	s.replays.Wait()
	drv.wait(t)
	firstJournal, found := journalOf(cfg).find(e1)
	if !found || firstJournal.Status != statusAccepted || firstJournal.Run == "" {
		t.Fatalf("first replay journal = %+v (found=%v), want accepted with run", firstJournal, found)
	}
	// Simulate crash before removing the .taking file.
	if err := fsx.Write(savedPath+takingExt, savedRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	s.keep(ctx)
	s.replays.Wait()
	if s.Held(cfg) != 0 {
		t.Fatalf("Held() after recovering journaled .taking = %d, want 0", s.Held(cfg))
	}
	if got := drv.count(); got != 1 {
		t.Fatalf("driver run count after journaled .taking = %d, want 1", got)
	}

	// 2. Journal still held, file marked Dispatching, ledger has an attempt with webhook:<route>/<entry>: accepted without second run.
	e2 := admitHeld(t, cfg, buildHook.Name, "id-2")
	priorRun, err := host.Dispatch(ctx, runner.Request{
		Profile: cfg.Profile(),
		Source:  Source,
		Origin:  buildHook.Name,
		Title:   "Webhook build",
		Text:    "already started",
		Events:  []string{eventKey(buildHook.Name, e2)},
		Deliver: runner.Local,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	drv.wait(t)
	beforeLedger := drv.count()
	writeHeldFile(t, filepath.Join(heldFolder(cfg), e2+".json"+takingExt), heldEvent{
		Hook:        buildHook.Name,
		ID:          "id-2",
		Entry:       e2,
		Body:        []byte(`{"n":2}`),
		Count:       1,
		At:          time.Now(),
		Dispatching: time.Now(),
	})
	s.keep(ctx)
	s.replays.Wait()
	if s.Held(cfg) != 0 {
		t.Fatalf("Held() after ledger-matched .taking = %d, want 0", s.Held(cfg))
	}
	got2, found := journalOf(cfg).find(e2)
	if !found || got2.Status != statusAccepted || got2.Code != http.StatusAccepted || got2.Run != priorRun.ID {
		t.Fatalf("journal after ledger match = %+v (found=%v), want accepted / 202 / run %q", got2, found, priorRun.ID)
	}
	if attempts, err := host.Attempts(cfg, runner.Query{Kind: runner.KindRun, Event: eventKey(buildHook.Name, e2)}); err != nil || len(attempts) != 1 {
		t.Fatalf("ledger attempts for e2 = %+v, err=%v, want 1", attempts, err)
	}
	if got := drv.count(); got != beforeLedger {
		t.Fatalf("driver run count after ledger match = %d, want %d", got, beforeLedger)
	}

	// 3. Marked Dispatching with no attempt in the ledger: dispatched once.
	e3 := admitHeld(t, cfg, buildHook.Name, "id-3")
	beforeFresh := drv.count()
	writeHeldFile(t, filepath.Join(heldFolder(cfg), e3+".json"+takingExt), heldEvent{
		Hook:        buildHook.Name,
		ID:          "id-3",
		Entry:       e3,
		Body:        []byte(`{"n":3}`),
		Count:       1,
		At:          time.Now(),
		Dispatching: time.Now(),
	})
	s.keep(ctx)
	s.replays.Wait()
	drv.wait(t)
	if s.Held(cfg) != 0 {
		t.Fatalf("Held() after unrecorded Dispatching = %d, want 0", s.Held(cfg))
	}
	if got := drv.count(); got != beforeFresh+1 {
		t.Fatalf("driver run count after unrecorded Dispatching = %d, want %d", got, beforeFresh+1)
	}
	got3, found := journalOf(cfg).find(e3)
	if !found || got3.Status != statusAccepted || got3.Run == "" {
		t.Fatalf("journal after unrecorded Dispatching = %+v (found=%v), want accepted with run", got3, found)
	}

	// 4. CronJob route with an event already waiting on the job (Took returns true): not fired again.
	e4 := admitHeld(t, cfg, cronHook.Name, "id-4")
	sched.took[cronHook.CronJob+"\x00"+eventKey(cronHook.Name, e4)] = true
	writeHeldFile(t, filepath.Join(heldFolder(cfg), e4+".json"+takingExt), heldEvent{
		Hook:        cronHook.Name,
		ID:          "id-4",
		Entry:       e4,
		Body:        []byte(`{"n":4}`),
		Count:       1,
		At:          time.Now(),
		Dispatching: time.Now(),
	})
	s.keep(ctx)
	s.replays.Wait()
	if s.Held(cfg) != 0 {
		t.Fatalf("Held() after CronJob Took = %d, want 0", s.Held(cfg))
	}
	if sched.firedCount() != 0 {
		t.Fatalf("CronJob Event fired %d times when Took was true, want 0", sched.firedCount())
	}
	got4, found := journalOf(cfg).find(e4)
	if !found || got4.Status != statusAccepted || got4.Code != http.StatusAccepted {
		t.Fatalf("journal after CronJob Took = %+v (found=%v), want accepted / 202", got4, found)
	}

	// 5. Event with empty Entry is dispatched as before.
	beforeNoEntry := drv.count()
	writeHeldFile(t, filepath.Join(heldFolder(cfg), "noentry.json"), heldEvent{
		Hook:        buildHook.Name,
		ID:          "id-5",
		Entry:       "",
		Body:        []byte(`{"n":5}`),
		Count:       1,
		At:          time.Now(),
		Dispatching: time.Now(),
	})
	s.keep(ctx)
	s.replays.Wait()
	drv.wait(t)
	if s.Held(cfg) != 0 {
		t.Fatalf("Held() after empty-Entry replay = %d, want 0", s.Held(cfg))
	}
	if got := drv.count(); got != beforeNoEntry+1 {
		t.Fatalf("driver run count after empty-Entry replay = %d, want %d", got, beforeNoEntry+1)
	}
}
