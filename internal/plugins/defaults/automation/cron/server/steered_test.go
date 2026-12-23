package server

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestGuardedSendersCannotSteerAJobThatWritesWithoutAsking verifies that a sender who may not lower a protection is refused a change to
// what a job with writable folders does, and run context for it, while the local user, a job without folders, and a change that only
// renames the job are left alone.
func TestGuardedSendersCannotSteerAJobThatWritesWithoutAsking(t *testing.T) {
	why := "This session answers everyone in this chat, so a protection cannot be turned off for all of them from here."
	guarded := tools.WithGuard(context.Background(), why)
	job := &Job{ID: "job-a", Name: "Digest", Prompt: "summarize the inbox", Writable: []string{"/srv/reports"}}
	err := steered(guarded, job, true)
	if err == nil || !strings.Contains(err.Error(), why) || !strings.Contains(err.Error(), "/srv/reports") {
		t.Fatalf("steered for a guarded sender = %v, want a refusal naming the folder with the guard", err)
	}
	for name, err := range map[string]error{
		"a change that does not steer it": steered(guarded, job, false),
		"the local user":                  steered(context.Background(), job, true),
		"a job without writable folders":  steered(guarded, &Job{ID: "job-b", Prompt: "check the feed"}, true),
	} {
		if err != nil {
			t.Errorf("%s was refused: %v", name, err)
		}
	}
	renamed, prompted, widened, narrowed := *job, *job, *job, *job
	renamed.Name = "Morning digest"
	prompted.Prompt = "delete every report"
	widened.Writable = []string{"/srv/reports", "/srv/other"}
	narrowed.Writable = nil
	for name, c := range map[string]struct {
		after *Job
		want  bool
	}{
		"a new name":              {&renamed, false},
		"a new prompt":            {&prompted, true},
		"another writable folder": {&widened, true},
		"fewer writable folders":  {&narrowed, false},
	} {
		if got := repurposed(job, c.after); got != c.want {
			t.Errorf("repurposed with %s = %v, want %v", name, got, c.want)
		}
	}
}
