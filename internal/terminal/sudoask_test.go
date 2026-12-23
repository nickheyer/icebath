package terminal

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
)

type sudoHookRecorder struct {
	mu       sync.Mutex
	asked    int
	outcomes []string
}

func (r *sudoHookRecorder) Hooks(*config.Config) []hooks.Hook {
	return []hooks.Hook{
		{
			Point: hooks.HumanInputRequest,
			Name:  "test-sudo-asked",
			Run: func(_ context.Context, _ hooks.Event) (*hooks.Result, error) {
				r.mu.Lock()
				r.asked++
				r.mu.Unlock()
				return nil, nil
			},
		},
		{
			Point: hooks.HumanInputResolved,
			Name:  "test-sudo-resolved",
			Run: func(_ context.Context, ev hooks.Event) (*hooks.Result, error) {
				if ans, ok := ev.(hooks.HumanAnswered); ok {
					r.mu.Lock()
					r.outcomes = append(r.outcomes, ans.Outcome)
					r.mu.Unlock()
				}
				return nil, nil
			},
		},
	}
}

func asking(t *testing.T) (*Terminal, *config.Config) {
	t.Helper()
	term, cfg, _ := askingWithHooks(t)
	return term, cfg
}

func askingWithHooks(t *testing.T) (*Terminal, *config.Config, *sudoHookRecorder) {
	t.Helper()
	cfg := config.New(t.TempDir())
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	rec := &sudoHookRecorder{}
	h := hooks.New(cfg)
	h.Register(rec)
	return &Terminal{sudo: map[string]string{}, asks: newSudoAsks(), hooks: h}, cfg, rec
}

func shortSudoGrace(t *testing.T, d time.Duration) {
	t.Helper()
	prev := sudoLeftWait
	sudoLeftWait = d
	t.Cleanup(func() { sudoLeftWait = prev })
}

func TestNobodyListeningIsAskedNothing(t *testing.T) {
	term, cfg := asking(t)
	if password := term.AskSudo(context.Background(), cfg, "s1", "apt-get install x", nil); password != "" {
		t.Fatalf("expected empty password with no listeners, got %q", password)
	}
}

func TestAWindowAnswersAndThePasswordIsKeptForTheSession(t *testing.T) {
	term, cfg := asking(t)
	events, stop := term.SudoAsks("default", nil, nil)
	defer stop()
	got := make(chan string, 1)
	go func() { got <- term.AskSudo(context.Background(), cfg, "s1", "apt-get install x", nil) }()
	event := <-events
	if event.Ask.Command != "apt-get install x" || event.Ask.Session != "s1" || event.Ask.Profile != "default" {
		t.Fatalf("unexpected ask event: %+v", event)
	}
	if term.AnswerSudo("work", event.Ask.ID, "hunter2", nil) {
		t.Fatal("listener from another profile answered the ask")
	}
	if !term.AnswerSudo("default", event.Ask.ID, "hunter2", nil) {
		t.Fatal("AnswerSudo returned false for valid ask")
	}
	if password := <-got; password != "hunter2" {
		t.Fatalf("AskSudo() = %q, want hunter2", password)
	}
	if settled := <-events; settled.Settled != event.Ask.ID {
		t.Fatalf("expected Settled event for %s, got %+v", event.Ask.ID, settled)
	}
	if known := term.SudoKnown(cfg, "s1"); known != "hunter2" {
		t.Fatalf("SudoKnown() = %q, want hunter2", known)
	}
	if term.AnswerSudo("default", event.Ask.ID, "again", nil) {
		t.Fatal("AnswerSudo succeeded after ask was resolved")
	}
}

func TestAWindowThatComesLateHearsTheAskThatWaits(t *testing.T) {
	term, cfg := asking(t)
	first, stopFirst := term.SudoAsks("default", nil, nil)
	got := make(chan string, 1)
	go func() { got <- term.AskSudo(context.Background(), cfg, "", "systemctl restart icebath", nil) }()
	asked := <-first
	stopFirst()
	late, stopLate := term.SudoAsks("default", []string{asked.Ask.ID, "gone"}, nil)
	defer stopLate()
	if event := <-late; event.Ask.ID != asked.Ask.ID {
		t.Fatalf("late listener received %+v, want ask %s", event, asked.Ask.ID)
	}
	// Stale prompt IDs in shown receive Settled events; active prompts do not.
	if event := <-late; event.Settled != "gone" {
		t.Fatalf("late listener received %+v, want Settled event for gone", event)
	}
	term.AnswerSudo("default", asked.Ask.ID, "", nil)
	if password := <-got; password != "" {
		t.Fatalf("declined ask returned %q, want empty", password)
	}
	if known := term.SudoKnown(cfg, ""); known != "" {
		t.Fatalf("declined ask cached %q", known)
	}
}

func TestTheWaitEndsWithTheWork(t *testing.T) {
	term, cfg := asking(t)
	events, stop := term.SudoAsks("default", nil, nil)
	defer stop()
	ctx, cancel := context.WithCancel(context.Background())
	got := make(chan string, 1)
	go func() { got <- term.AskSudo(ctx, cfg, "s1", "make install", nil) }()
	asked := <-events
	cancel()
	if password := <-got; password != "" {
		t.Fatalf("cancelled ask returned %q, want empty", password)
	}
	if settled := <-events; settled.Settled != asked.Ask.ID {
		t.Fatalf("expected Settled event for %s, got %+v", asked.Ask.ID, settled)
	}
}

// TestSudoUnheardAfterOnlyListenerStops verifies a prompt whose only listener disconnects resolves as unheard after
// sudoLeftWait (well before sudoAskWait) and reports hook outcome "unheard".
func TestSudoUnheardAfterOnlyListenerStops(t *testing.T) {
	shortSudoGrace(t, 60*time.Millisecond)
	term, cfg, rec := askingWithHooks(t)
	events, stop := term.SudoAsks("default", nil, nil)
	start := time.Now()
	done := make(chan string, 1)
	go func() {
		pw, _ := term.askWindows(context.Background(), cfg, "s1", "apt-get update", false)
		done <- pw
	}()
	<-events
	stop()
	select {
	case pw := <-done:
		if pw != "" {
			t.Fatalf("expected empty password, got %q", pw)
		}
		if elapsed := time.Since(start); elapsed >= 5*time.Second {
			t.Fatalf("unheard prompt took %v, want close to sudoLeftWait", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("prompt did not resolve as unheard after only listener stopped")
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.outcomes) != 1 || rec.outcomes[0] != sudoUnheard {
		t.Fatalf("hook outcomes = %v, want [%q]", rec.outcomes, sudoUnheard)
	}
}

// TestSudoSecondListenerWithinGraceAnswers verifies a listener subscribing during the grace window receives the
// pending prompt and can answer it.
func TestSudoSecondListenerWithinGraceAnswers(t *testing.T) {
	shortSudoGrace(t, 120*time.Millisecond)
	term, cfg := asking(t)
	first, stopFirst := term.SudoAsks("default", nil, nil)
	done := make(chan string, 1)
	go func() { done <- term.AskSudo(context.Background(), cfg, "s1", "systemctl reload foo", nil) }()
	asked := <-first
	stopFirst()

	time.Sleep(25 * time.Millisecond)
	second, stopSecond := term.SudoAsks("default", nil, nil)
	defer stopSecond()
	heard := <-second
	if heard.Ask.ID != asked.Ask.ID {
		t.Fatalf("second listener got ask %q, want %q", heard.Ask.ID, asked.Ask.ID)
	}
	// Wait past the original grace period to prove the grace timer was cancelled.
	time.Sleep(150 * time.Millisecond)
	if !term.AnswerSudo("default", asked.Ask.ID, "resumed-pw", nil) {
		t.Fatal("AnswerSudo returned false after second listener took over")
	}
	if pw := <-done; pw != "resumed-pw" {
		t.Fatalf("AskSudo() = %q, want resumed-pw", pw)
	}
}

// TestSudoTwoListenersOneStopsKeepsWaiting verifies stopping one of two active listeners does not arm the grace timer.
func TestSudoTwoListenersOneStopsKeepsWaiting(t *testing.T) {
	shortSudoGrace(t, 60*time.Millisecond)
	term, cfg := asking(t)
	first, stopFirst := term.SudoAsks("default", nil, nil)
	second, stopSecond := term.SudoAsks("default", nil, nil)
	defer stopSecond()
	done := make(chan string, 1)
	go func() { done <- term.AskSudo(context.Background(), cfg, "s1", "make install", nil) }()
	asked := <-first
	<-second
	stopFirst()
	time.Sleep(120 * time.Millisecond)
	select {
	case pw := <-done:
		t.Fatalf("prompt resolved early (%q) while second listener was still active", pw)
	default:
	}
	if !term.AnswerSudo("default", asked.Ask.ID, "still-here", nil) {
		t.Fatal("AnswerSudo returned false while second listener remained")
	}
	if pw := <-done; pw != "still-here" {
		t.Fatalf("AskSudo() = %q, want still-here", pw)
	}
}

// TestSudoFullBufferListenerDoesNotCountAsShown verifies a full-channel listener never counts as showing a prompt:
// alone it returns unheard immediately without firing HumanInput, and beside a healthy listener it does not keep the
// prompt alive once the healthy listener leaves.
func TestSudoFullBufferListenerDoesNotCountAsShown(t *testing.T) {
	shortSudoGrace(t, 60*time.Millisecond)

	t.Run("only listener full returns immediately without firing hook", func(t *testing.T) {
		term, cfg, rec := askingWithHooks(t)
		full, stopFull := term.SudoAsks("default", nil, nil)
		defer stopFull()
		// Fill the listener's channel buffer completely via tell().
		term.asks.mu.Lock()
		for range cap(full) {
			term.asks.tell("default", SudoEvent{Settled: "filler"})
		}
		term.asks.mu.Unlock()

		start := time.Now()
		pw, outcome := term.askWindows(context.Background(), cfg, "s1", "id", false)
		if pw != "" || outcome != sudoUnheard {
			t.Fatalf("askWindows() = (%q, %q), want (\"\", %q)", pw, outcome, sudoUnheard)
		}
		if elapsed := time.Since(start); elapsed >= sudoLeftWait {
			t.Fatalf("full-only listener stalled %v, want immediate unheard return", elapsed)
		}
		rec.mu.Lock()
		defer rec.mu.Unlock()
		if rec.asked != 0 || len(rec.outcomes) != 0 {
			t.Fatalf("full-only listener fired hooks: asked=%d outcomes=%v", rec.asked, rec.outcomes)
		}
	})

	t.Run("full listener alongside healthy listener", func(t *testing.T) {
		term, cfg := asking(t)
		full, stopFull := term.SudoAsks("default", nil, nil)
		defer stopFull()
		term.asks.mu.Lock()
		for range cap(full) {
			term.asks.tell("default", SudoEvent{Settled: "filler"})
		}
		term.asks.mu.Unlock()

		healthy, stopHealthy := term.SudoAsks("default", nil, nil)
		done := make(chan string, 1)
		go func() {
			_, outcome := term.askWindows(context.Background(), cfg, "s1", "id", false)
			done <- outcome
		}()
		<-healthy
		stopHealthy()
		select {
		case outcome := <-done:
			if outcome != sudoUnheard {
				t.Fatalf("outcome = %q, want %q", outcome, sudoUnheard)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("full-channel listener prevented prompt from resolving as unheard")
		}
	})
}

// TestAnswerSudoRespectsAllowedFilter verifies AnswerSudo rejects calls whose allowed predicate returns false while
// keeping the prompt pending, and accepts nil or approving predicates.
func TestAnswerSudoRespectsAllowedFilter(t *testing.T) {
	term, cfg := asking(t)
	events, stop := term.SudoAsks("default", nil, nil)
	defer stop()
	done := make(chan string, 1)
	go func() { done <- term.AskSudo(context.Background(), cfg, "s1", "apt-get install y", nil) }()
	asked := <-events

	if term.AnswerSudo("default", asked.Ask.ID, "wrong-window", func(SudoAsk) bool { return false }) {
		t.Fatal("AnswerSudo accepted a prompt rejected by allowed filter")
	}
	select {
	case pw := <-done:
		t.Fatalf("prompt resolved unexpectedly with %q after rejected AnswerSudo", pw)
	default:
	}
	if !term.AnswerSudo("default", asked.Ask.ID, "right-window", func(a SudoAsk) bool { return a.Session == "s1" }) {
		t.Fatal("AnswerSudo rejected a prompt accepted by allowed filter")
	}
	if pw := <-done; pw != "right-window" {
		t.Fatalf("AskSudo() = %q, want right-window", pw)
	}
}

// TestSudoAnsweredDuringGraceReturnsPassword verifies an answer arriving while the disconnect grace timer is running
// still succeeds and returns the password.
func TestSudoAnsweredDuringGraceReturnsPassword(t *testing.T) {
	shortSudoGrace(t, 200*time.Millisecond)
	term, cfg := asking(t)
	events, stop := term.SudoAsks("default", nil, nil)
	done := make(chan string, 1)
	go func() { done <- term.AskSudo(context.Background(), cfg, "s1", "sudo thing", nil) }()
	asked := <-events
	stop()
	time.Sleep(25 * time.Millisecond)
	if !term.AnswerSudo("default", asked.Ask.ID, "in-grace", nil) {
		t.Fatal("AnswerSudo returned false during grace window")
	}
	if pw := <-done; pw != "in-grace" {
		t.Fatalf("AskSudo() = %q, want in-grace", pw)
	}
}

// TestSudoOwnershipTransferPrunesShown verifies moving session ownership away from a subscribed window prunes it from
// shown so the grace timer arms when no owning window remains, or hands off to the new owning window when subscribed.
func TestSudoOwnershipTransferPrunesShown(t *testing.T) {
	shortSudoGrace(t, 60*time.Millisecond)

	t.Run("moves to unsubscribed window", func(t *testing.T) {
		term, cfg := asking(t)
		var holder atomic.Value
		holder.Store("w1")
		term.Holding(func(string) string { return holder.Load().(string) })

		w1, stopW1 := term.SudoAsks("default", nil, func(ask SudoAsk) bool { return term.SudoFor("w1", ask) })
		defer stopW1()
		done := make(chan string, 1)
		go func() {
			_, outcome := term.askWindows(context.Background(), cfg, "s1", "whoami", false)
			done <- outcome
		}()
		asked := <-w1
		holder.Store("w2")

		select {
		case outcome := <-done:
			if outcome != sudoUnheard {
				t.Fatalf("outcome after ownership move = %q, want %q", outcome, sudoUnheard)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("prompt did not resolve as unheard after session ownership moved to unsubscribed window")
		}
		if settled := <-w1; settled.Settled != asked.Ask.ID {
			t.Fatalf("w1 did not receive Settled for %s, got %+v", asked.Ask.ID, settled)
		}
	})

	t.Run("moves to subscribed window", func(t *testing.T) {
		term, cfg := asking(t)
		var holder atomic.Value
		holder.Store("w1")
		term.Holding(func(string) string { return holder.Load().(string) })

		w1, stopW1 := term.SudoAsks("default", nil, func(ask SudoAsk) bool { return term.SudoFor("w1", ask) })
		defer stopW1()
		w2, stopW2 := term.SudoAsks("default", nil, func(ask SudoAsk) bool { return term.SudoFor("w2", ask) })
		defer stopW2()

		done := make(chan string, 1)
		go func() { done <- term.AskSudo(context.Background(), cfg, "s1", "whoami", nil) }()
		asked := <-w1
		holder.Store("w2")

		select {
		case handed := <-w2:
			if handed.Ask.ID != asked.Ask.ID {
				t.Fatalf("w2 received ask %q, want %q", handed.Ask.ID, asked.Ask.ID)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("w2 did not receive prompt after taking session ownership")
		}
		if !term.AnswerSudo("default", asked.Ask.ID, "from-w2", func(ask SudoAsk) bool { return term.SudoFor("w2", ask) }) {
			t.Fatal("w2 could not answer prompt after taking session ownership")
		}
		if pw := <-done; pw != "from-w2" {
			t.Fatalf("AskSudo() = %q, want from-w2", pw)
		}
	})
}

// TestSudoAsksFilterSyncsPendingAndStalePrompts verifies SudoAsks evaluates hears for pending prompts on subscribe,
// settling ineligible shown IDs while delivering eligible pending prompts.
func TestSudoAsksFilterSyncsPendingAndStalePrompts(t *testing.T) {
	term, cfg := asking(t)
	term.Holding(func(session string) string {
		if session == "s1" {
			return "w1"
		}
		return ""
	})
	w1, stopW1 := term.SudoAsks("default", nil, func(ask SudoAsk) bool { return term.SudoFor("w1", ask) })
	defer stopW1()

	done := make(chan string, 1)
	go func() { done <- term.AskSudo(context.Background(), cfg, "s1", "apt-get update", nil) }()
	asked := <-w1

	// A second window not holding s1 receives Settled for both the ineligible pending ID and a stale ID.
	w2, stopW2 := term.SudoAsks("default", []string{asked.Ask.ID, "stale"}, func(ask SudoAsk) bool { return term.SudoFor("w2", ask) })
	defer stopW2()
	first := <-w2
	second := <-w2
	if first.Settled != asked.Ask.ID || second.Settled != "stale" {
		t.Fatalf("w2 initial events = (%+v, %+v), want Settled for %q and %q", first, second, asked.Ask.ID, "stale")
	}

	// Reconnecting as w1 receives the active prompt and Settled only for the stale ID.
	w1Again, stopW1Again := term.SudoAsks("default", []string{asked.Ask.ID, "stale"}, func(ask SudoAsk) bool { return term.SudoFor("w1", ask) })
	defer stopW1Again()
	ev1 := <-w1Again
	ev2 := <-w1Again
	if ev1.Ask.ID != asked.Ask.ID || ev2.Settled != "stale" {
		t.Fatalf("w1 reconnect events = (%+v, %+v), want Ask %q then Settled stale", ev1, ev2, asked.Ask.ID)
	}

	if !term.AnswerSudo("default", asked.Ask.ID, "pw", func(ask SudoAsk) bool { return term.SudoFor("w1", ask) }) {
		t.Fatal("AnswerSudo returned false for holding window")
	}
	if pw := <-done; pw != "pw" {
		t.Fatalf("AskSudo() = %q, want pw", pw)
	}
}
