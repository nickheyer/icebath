package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
)

// mover is a driver that puts its run in the first session it lists and moves the run on to each later session the way a compression
// does. A cut run from its source runs again from the start.
type mover struct {
	// sessions lists the sessions the run moves through: the session made for the run, then each continuation
	sessions []string
	// steps lets the driver move on to the next session and then end the reply. With a nil steps, the driver never waits
	steps chan struct{}
	// hold keeps the reply running until its run is stopped
	hold bool
	// bare ends the reply with a failure and without a session
	bare bool
}

func (*mover) Sources() []Source { return []Source{{Name: "test", Title: "Test"}} }

func (m *mover) Drive(ctx context.Context, run *Run) (Reply, error) {
	for i, session := range m.sessions {
		if i > 0 && !m.wait(ctx) {
			return Reply{}, nil
		}
		run.In(session)
	}
	if m.hold {
		<-ctx.Done()
		return Reply{}, nil
	}
	if !m.wait(ctx) {
		return Reply{}, nil
	}
	if m.bare {
		return Reply{}, errors.New("The model could not be reached.")
	}
	return Reply{Session: m.sessions[len(m.sessions)-1], Text: "Finished."}, nil
}

// wait returns true once the test lets the driver move on, and false once the run is stopped first.
func (m *mover) wait(ctx context.Context) bool {
	if m.steps == nil {
		return true
	}
	select {
	case <-m.steps:
		return true
	case <-ctx.Done():
		return false
	}
}

func (*mover) Note(context.Context, string, string) error { return nil }
func (*mover) Idle(string) bool                           { return true }

func (*mover) TakeUp(_ context.Context, _ *config.Config, cut Cut) Taking {
	return Taking{Way: TakeRerun, Request: cut.Again()}
}

// work is the request that every test here runs.
func work() Request {
	return Request{Profile: "default", Source: "test", Origin: "o1", Title: "Work", Text: "Work."}
}

func TestLedgerFollowsTheRunSession(t *testing.T) {
	t.Run("the attempt shows the session while the run is active and after a continuation moves the run", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			m := &mover{sessions: []string{"session-made", "session-continued"}, steps: make(chan struct{})}
			rn, cfg := runnerOn(t, settingsOf(t), m)
			rn.Start(t.Context())
			run, err := rn.Dispatch(t.Context(), work(), nil)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			made, err := rn.Attempts(cfg, Query{Session: "session-made"})
			if err != nil {
				t.Fatal(err)
			}
			if len(made) != 1 || made[0].Run != run.ID || made[0].Kind != KindRun || made[0].Status != AttemptRunning ||
				!made[0].Finished.IsZero() {
				t.Fatalf("the attempt while the run is active in the session made for it: %+v", made)
			}
			m.steps <- struct{}{}
			synctest.Wait()
			moved, err := rn.Attempts(cfg, Query{Run: run.ID})
			if err != nil {
				t.Fatal(err)
			}
			if len(moved) != 1 || moved[0].ID != made[0].ID || moved[0].Status != AttemptRunning ||
				moved[0].Session != "session-continued" {
				t.Fatalf("the attempt after a continuation moved the active run: %+v", moved)
			}
			if before, err := rn.Attempts(cfg, Query{Session: "session-made"}); err != nil || len(before) != 0 {
				t.Fatalf("attempts still in the session before the continuation: %+v, %v", before, err)
			}
			if live := rn.Live("default"); len(live) != 1 || live[0].ID != run.ID || live[0].Session != "session-continued" {
				t.Fatalf("the live record after the continuation: %+v", live)
			}
			m.steps <- struct{}{}
			synctest.Wait()
			done, err := rn.Attempts(cfg, Query{Session: "session-continued"})
			if err != nil {
				t.Fatal(err)
			}
			if len(done) != 1 || done[0].ID != made[0].ID || done[0].Status != AttemptCompleted || done[0].Finished.IsZero() {
				t.Fatalf("the attempt once the run ended: %+v", done)
			}
			if err := rn.Close(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
		})
	})

	t.Run("a reply that ends without a session keeps the run session in the ledger and the record", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			rn, cfg := runnerOn(t, settingsOf(t), &mover{sessions: []string{"session-made"}, bare: true})
			rn.Start(t.Context())
			run, err := rn.Dispatch(t.Context(), work(), nil)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			ended, err := rn.Attempts(cfg, Query{Run: run.ID})
			if err != nil {
				t.Fatal(err)
			}
			if len(ended) != 1 || ended[0].Status != AttemptFailed || ended[0].Session != "session-made" ||
				!strings.Contains(ended[0].Error, "The model could not be reached.") {
				t.Fatalf("the failed attempt: %+v", ended)
			}
			records := map[string]Record{}
			for _, record := range rn.Recent("default") {
				records[record.ID] = record
			}
			if got := records[run.ID]; got.State != Failed || got.Session != "session-made" || got.Reply.Session != "session-made" {
				t.Fatalf("the failed run as kept: %+v", got)
			}
			if err := rn.Close(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Minute)
			synctest.Wait()
		})
	})

	t.Run("a run cut off when its icebath died keeps its session, and the attempt that takes it up records its own", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := settingsOf(t)
			a, _ := runnerOn(t, dir, &mover{sessions: []string{"session-made"}, hold: true})
			run, err := a.Dispatch(t.Context(), work(), nil)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			time.Sleep(6 * time.Second)
			synctest.Wait()
			// Process a dies without a stop: its locks go with it, and none of its runs finish
			die(a)
			b, cfg := runnerOn(t, dir, &mover{sessions: []string{"session-again"}})
			b.Start(t.Context())
			synctest.Wait()
			time.Sleep(3 * sweep)
			synctest.Wait()
			attempts, err := b.Attempts(cfg, Query{Run: run.ID})
			if err != nil {
				t.Fatal(err)
			}
			if len(attempts) != 2 || attempts[0].Number != 2 || attempts[0].Status != AttemptCompleted ||
				attempts[0].Session != "session-again" || attempts[1].Number != 1 || attempts[1].Status != AttemptInterrupted ||
				attempts[1].Session != "session-made" {
				t.Fatalf("the attempts for the run that was taken up again: %+v", attempts)
			}
			cut, err := b.Attempts(cfg, Query{Session: "session-made"})
			if err != nil {
				t.Fatal(err)
			}
			if len(cut) != 1 || cut[0].ID != attempts[1].ID {
				t.Fatalf("the attempts in the dead icebath's session: %+v", cut)
			}
			for _, rn := range []*Runner{b, a} {
				if err := rn.Close(); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(time.Minute)
			synctest.Wait()
		})
	})
}

// A run's turn is a compute, cron or kanban execution, and the run hands its kind and its admission identity to the driver as asked. A run
// of any other kind, a child execution among them, is refused before anything of it is recorded.
func TestRunKinds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rn, cfg := runnerOn(t, settingsOf(t), &mover{sessions: []string{"session-made"}})
		ran := map[string]bool{}
		for _, kind := range []workers.Kind{"", workers.KindCompute, workers.KindCron, workers.KindKanban} {
			request := work()
			request.Worker, request.Principal, request.RequestID = string(kind), authority.CronPrincipal, "request-"+string(kind)
			run, err := rn.Run(t.Context(), request)
			if err != nil {
				t.Fatalf("a run of the kind %q: %v", kind, err)
			}
			if run.State != Done || run.Worker != string(kind) || run.Principal != authority.CronPrincipal ||
				run.RequestID != "request-"+string(kind) || run.Hosted != nil {
				t.Fatalf("the run of the kind %q as its driver had it: %+v", kind, run.Request)
			}
			ran[run.ID] = true
		}
		for _, kind := range []string{string(workers.KindChild), "batch"} {
			request := work()
			request.Worker = kind
			run, err := rn.Run(t.Context(), request)
			if err == nil || run != nil || err.Error() != "A run can't be a "+kind+
				" execution, so it did not start. A run is a cron, kanban or compute execution." {
				t.Fatalf("a run of the kind %q: %+v, %v", kind, run, err)
			}
		}
		attempts, err := rn.Attempts(cfg, Query{})
		if err != nil {
			t.Fatal(err)
		}
		if len(attempts) != len(ran) {
			t.Fatalf("the attempts in the ledger: %+v, want one for each of the %d runs that started", attempts, len(ran))
		}
		for _, attempt := range attempts {
			if !ran[attempt.Run] || attempt.Status != AttemptCompleted {
				t.Fatalf("an attempt in the ledger: %+v", attempt)
			}
		}
		if live := rn.Live("default"); len(live) != 0 {
			t.Fatalf("runs still recorded as active: %+v", live)
		}
		if kept := rn.Recent("default"); len(kept) != len(ran) {
			t.Fatalf("the ended runs kept: %+v, want the %d that started", kept, len(ran))
		}
		if err := rn.Close(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		synctest.Wait()
	})
}

// keeper is a mover whose cut runs run again from the start. It hands each run that took a cut run up to took once that run ended
type keeper struct {
	mover
	took chan *Run
}

func (k *keeper) TakeUp(_ context.Context, _ *config.Config, cut Cut) Taking {
	return Taking{Way: TakeRerun, Request: cut.Again(), Ended: func(run *Run) { k.took <- run }}
}

// A run cut off when its icebath died keeps its execution kind when another icebath takes it up again. Who its message is admitted for
// and its request id are values of the process that ran it, so the run that takes it up starts without them.
func TestTakenUpRunKeepsItsKind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := settingsOf(t)
		a, _ := runnerOn(t, dir, &mover{sessions: []string{"session-made"}, hold: true})
		request := work()
		request.Worker, request.Principal, request.RequestID = string(workers.KindCron), authority.CronPrincipal, "request-cut"
		run, err := a.Dispatch(t.Context(), request, nil)
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(6 * time.Second)
		synctest.Wait()
		// Process a dies without a stop: its locks go with it, and none of its runs finish
		die(a)
		k := &keeper{mover: mover{sessions: []string{"session-again"}}, took: make(chan *Run, 1)}
		b, _ := runnerOn(t, dir, k)
		b.Start(t.Context())
		synctest.Wait()
		time.Sleep(3 * sweep)
		synctest.Wait()
		select {
		case again := <-k.took:
			if again.ID != run.ID || again.Attempt != 2 || again.State != Done || again.Worker != string(workers.KindCron) ||
				again.Principal != "" || again.RequestID != "" {
				t.Fatalf("the run that took the cut run up: %+v", again.Request)
			}
		default:
			t.Fatal("no icebath took the cut run up")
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
