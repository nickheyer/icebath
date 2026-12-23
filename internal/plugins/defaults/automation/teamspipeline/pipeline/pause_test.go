package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	pipelineconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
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

func TestStartWakesOnExternalStateWrite(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	pipelineconfig.Register(cfg)
	graphs := msgraph.New(cfg, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()

	host := runner.New(cfg, nil, &sessions.Registry{}, nil)
	defer host.Close()
	host.Notices(fsx.NewWatch, nil)
	// Claim schedule ownership for default before Start runs so only the external state write shifts it.
	if !host.Starts("default") {
		t.Fatal("runner does not own default profile")
	}
	host.Starting()

	p := New(cfg, host, nil, &graphs.Registry, Helpers{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.Start(ctx, host) }()
	// Wait for Start to register its file watch and complete its initial empty pass.
	time.Sleep(50 * time.Millisecond)
	host.Start(ctx)
	time.Sleep(50 * time.Millisecond)

	now := time.Now().UTC()
	if err := Update(t.Context(), cfg, func(state *State) error {
		state.Jobs["job-external"] = &Job{ID: "job-external", Event: "evt-ext", Status: Received, Created: now, Updated: now,
			Meeting: Meeting{ID: "meeting-ext"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	var status string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		state, err := Load(cfg)
		if err != nil {
			continue
		}
		if job := state.Jobs["job-external"]; job != nil && job.Status != Received {
			status = job.Status
			break
		}
	}
	cancel()
	<-done
	if status == "" || status == Received {
		t.Fatalf("external Received job was not attempted without Wake (status=%q)", status)
	}
}

type failTasks struct{ t *testing.T }

func (f failTasks) Tasks() []auxiliary.Task {
	f.t.Fatal("summarizer was called while resuming a Delivering job")
	return nil
}

func TestDeliveringJobResumesWithoutResummarizing(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	pipelineconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()

	host := runner.New(cfg, nil, &sessions.Registry{}, nil)
	defer host.Close()
	tasks := &auxiliary.Registry{}
	tasks.Register(failTasks{t: t})
	p := New(cfg, host, nil, nil, Helpers{Tasks: tasks})

	now := time.Now().UTC()
	if err := Update(t.Context(), cfg, func(state *State) error {
		state.Jobs["job-deliver"] = &Job{
			ID:      "job-deliver",
			Event:   "evt-deliver",
			Status:  Delivering,
			Created: now,
			Updated: now,
			Meeting: Meeting{ID: "meeting-deliver", Subject: "Weekly sync"},
			Summary: &Summary{Title: "Weekly sync", Text: "Everything is on track."},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Cancelling while a summary is already saved preserves Delivering rather than resetting to Received.
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if got, err := p.Run(canceled, cfg, "job-deliver", false); err == nil || got.Status != Delivering {
		t.Fatalf("canceled Run = status %q, err %v; want Delivering with error", got.Status, err)
	}

	got, err := p.Run(t.Context(), cfg, "job-deliver", false)
	if err != nil {
		t.Fatalf("resumed Run failed: %v", err)
	}
	if got.Status != Completed {
		t.Fatalf("resumed job status = %q, want %q", got.Status, Completed)
	}
}

// Verify that parseResource reads organizer, meeting, transcript, and recording IDs from Graph resource paths in both forms, drops a
// collection endpoint in the meeting position, and that readVTT writes cues as timed speaker lines.
func TestResourcesAndTranscriptsAreRead(t *testing.T) {
	for text, want := range map[string][4]string{
		"users('u1')/onlineMeetings('m1')/transcripts('t1')":     {"u1", "m1", "t1", ""},
		"/Users/u2/OnlineMeetings/m2/recordings/r2":              {"u2", "m2", "", "r2"},
		"communications/onlineMeetings/m3/transcripts/t3":        {"", "m3", "t3", ""},
		"communications/onlineMeetings/getAllTranscripts":        {"", "", "", ""},
		"users/u4/onlineMeetings/Recordings":                     {"u4", "", "", ""},
		"users('u%205')/onlineMeetings('m%2F5')/recordings('x')": {"u 5", "m/5", "", "x"},
	} {
		o, m, tr, r := parseResource(text)
		if got := [4]string{o, m, tr, r}; got != want {
			t.Errorf("parseResource(%q) = %q, want %q", text, got, want)
		}
	}
	vtt := "WEBVTT\n\n1\n00:01:02.345 --> 00:01:04.000\n<v Ada Lovelace>Hello <b>there</b></v>\n\n1:02:03,000 --> 1:02:04,000\nplain <i>line</i>\n"
	if got, want := readVTT(vtt), "[00:01:02] Ada Lovelace: Hello there\n[01:02:03] plain line"; got != want {
		t.Errorf("readVTT = %q, want %q", got, want)
	}
}
