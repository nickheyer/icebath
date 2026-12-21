package runner

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A run that icebath begins closing under, after the run began and before it took its slot, ends without having had its turn. Its slot
// is free again the moment drive releases it, so a run still admitted after being stopped would take and release that slot for good.
func TestARunAdmittedAsTheRunnerClosesEnds(t *testing.T) {
	rn, _ := runnerOn(t, settingsOf(t))
	// The pause check is the first thing a run does on its way to a slot, so the runner starts closing right there.
	var once sync.Once
	rn.Pausing(func(string) string {
		once.Do(func() {
			rn.mu.Lock()
			rn.closing = true
			rn.mu.Unlock()
		})
		return ""
	})
	var worked atomic.Bool
	type outcome struct {
		run *Run
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		run, err := rn.Run(t.Context(), Request{
			Profile: "default",
			Source:  "test",
			Prepare: func(context.Context, *Run) (string, *Reply, error) {
				worked.Store(true)
				return "", &Reply{Text: "ok"}, nil
			},
		})
		done <- outcome{run: run, err: err}
	}()
	select {
	case got := <-done:
		if worked.Load() {
			t.Fatal("the run had its turn although icebath was closing")
		}
		if errors.Is(got.err, ErrLeft) {
			return
		}
		if got.err != nil {
			t.Fatalf("Run failed: %v", got.err)
		}
		if got.run.State != Stopped || !got.run.Reply.Unstarted {
			t.Fatalf("Run ended with state=%q reply=%+v, want it stopped before its turn", got.run.State, got.run.Reply)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the run never ended: it goes on taking and releasing its slot")
	}
}
