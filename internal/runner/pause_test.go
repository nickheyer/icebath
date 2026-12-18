package runner

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDriveChecksPauseWithoutHoldingRunnerLock(t *testing.T) {
	rn, _ := runnerOn(t, settingsOf(t))
	var calls atomic.Int32
	var paused atomic.Bool
	requeued := make(chan struct{})
	var once sync.Once
	rn.Pausing(func(profile string) string {
		// Acquiring r.mu via Awaiting would deadlock if drive called Pausing under the lock.
		awaiting := rn.Awaiting(profile)
		switch calls.Add(1) {
		case 1:
			return ""
		case 2:
			paused.Store(true)
			return "paused for test"
		default:
			if paused.Load() {
				if awaiting["test"] == 1 {
					once.Do(func() { close(requeued) })
				}
				return "paused for test"
			}
			return ""
		}
	})

	go func() {
		<-requeued
		paused.Store(false)
		rn.Unheld()
	}()

	run, err := rn.Run(t.Context(), Request{
		Profile: "default",
		Source:  "test",
		Prepare: func(context.Context, *Run) (string, *Reply, error) {
			return "", &Reply{Text: "ok"}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if run.State != Done || run.Reply.Text != "ok" {
		t.Fatalf("Run finished with state=%q reply=%+v, want Done/ok", run.State, run.Reply)
	}
	if calls.Load() < 4 {
		t.Fatalf("pause callback called %d times, want at least 4 (admit, post-admit pause, requeued, resumed)", calls.Load())
	}
}
