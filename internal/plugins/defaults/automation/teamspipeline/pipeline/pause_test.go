package pipeline

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

func TestPauseBlocksNewMeetingJobsUntilTheDispatcherInterruptsActiveWork(t *testing.T) {
	cfg := config.New(t.TempDir())
	defer cfg.Close()
	host := runner.New(cfg, nil, &sessions.Registry{}, nil)
	defer host.Close()
	p := New(cfg, host, nil, nil, Helpers{})
	ctx, finish, err := p.admit(t.Context(), "default", "active")
	if err != nil {
		t.Fatal(err)
	}
	defer finish()
	host.Pausing(func(string) string { return "paused" })
	if _, end, err := p.admit(t.Context(), "default", "later"); err == nil {
		end()
		t.Fatal("admitted a new job while paused")
	}
	if ctx.Err() != nil {
		t.Fatal("interrupted an active job without a Halt request")
	}
	if stopped := p.Halt("default"); stopped != 1 || ctx.Err() == nil {
		t.Fatalf("Halt stopped %d jobs, active context error %v", stopped, ctx.Err())
	}
}
