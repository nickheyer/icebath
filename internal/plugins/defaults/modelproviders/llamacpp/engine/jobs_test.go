package engine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// jobsProfile returns the settings of a profile default in a folder of its own.
func jobsProfile(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.New(t.TempDir())
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// unreached sends every Hugging Face request of the test through a proxy nothing listens on, so a download fails at once and the
// test never reaches the network.
func unreached(t *testing.T) {
	t.Helper()
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(name, "http://127.0.0.1:1")
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
}

// closes waits for signal to close and fails the test when it does not within a few seconds.
func closes(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s woke no watcher", what)
	}
}

// ended waits on the jobs signal until the job id no longer runs, and returns it.
func ended(t *testing.T, e *Engine, id string) Job {
	t.Helper()
	deadline := time.After(20 * time.Second)
	for {
		changed := e.JobsChanged()
		j, ok := e.Job(id)
		if !ok {
			t.Fatalf("job %s is gone", id)
		}
		if j.State != Running {
			return j
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("job %s still runs: %+v", id, j)
		}
	}
}

// TestJobsChangedWakesOnEveryChangeOfAJob verifies that starting a job, each step of it and its end close the jobs signal, and that its
// end also wakes the watchers of the overview and the catalog, since a job that ended may have added a model or an engine.
func TestJobsChangedWakesOnEveryChangeOfAJob(t *testing.T) {
	e := New(jobsProfile(t), nil, nil, nil, nil)
	starting, overview, catalog := e.JobsChanged(), e.OverviewChanged(), e.CatalogChanged()
	moving, releasing := make(chan struct{}), make(chan struct{})
	j := e.start(&Job{Kind: Check, Title: "model-a", Model: "model-a"}, func(_ context.Context, step func(func(*Job))) error {
		<-moving
		step(func(j *Job) { j.Phase = "Checking model-a.gguf" })
		<-releasing
		return nil
	})
	closes(t, starting, "Starting a job")
	if j.ID == "" || j.State != Running || j.Pausable() || j.Resumable() {
		t.Fatalf("started job = %+v, want a running check job that neither pauses nor resumes", j)
	}
	stepping := e.JobsChanged()
	close(moving)
	closes(t, stepping, "A step of a job")
	if got, _ := e.Job(j.ID); got.Phase != "Checking model-a.gguf" {
		t.Fatalf("phase after the step = %q, want the one the step set", got.Phase)
	}
	ending := e.JobsChanged()
	close(releasing)
	closes(t, ending, "The end of a job")
	closes(t, overview, "The end of a job, for the overview,")
	closes(t, catalog, "The end of a job, for the catalog,")
	if got := ended(t, e, j.ID); got.State != Done || got.Ended.IsZero() || got.Resumable() {
		t.Fatalf("ended job = %+v, want done, with an end time, and not resumable", got)
	}
}

// TestPauseKeepsADownloadToResume verifies that Pause wakes the watchers at once, that a paused download ends paused even when the
// step it was in reports the cancellation in words of its own, that a step after Pause changes nothing, and that the paused job says
// how to continue it and can be resumed but not paused again.
func TestPauseKeepsADownloadToResume(t *testing.T) {
	e := New(jobsProfile(t), nil, nil, nil, nil)
	chosen := Wanted{Repo: "vendor/model-a-GGUF", Paths: []string{"model-a-Q4_K_M.gguf"}}
	j := e.start(&Job{Kind: Download, Title: chosen.Repo, Model: chosen.Repo, wanted: chosen},
		func(ctx context.Context, step func(func(*Job))) error {
			<-ctx.Done()
			step(func(j *Job) { j.Phase = "Downloading model-a" })
			return errors.New("Failed to reach Hugging Face: the request was cancelled.")
		})
	if !j.Pausable() {
		t.Fatalf("running download = %+v, want it pausable", j)
	}
	pausing := e.JobsChanged()
	if !e.Pause(j.ID) {
		t.Fatal("Pause of a running download = false, want true")
	}
	closes(t, pausing, "Pausing a job")
	got := ended(t, e, j.ID)
	if got.State != Paused || got.Phase != "Paused" || got.Detail != "Partial download saved. Resume the job to continue it." ||
		got.Error != "" {
		t.Fatalf("paused download = %+v, want paused with the resume detail and no error", got)
	}
	if !got.Resumable() || got.Pausable() {
		t.Fatalf("paused download resumable %v, pausable %v, want resumable only", got.Resumable(), got.Pausable())
	}
	if e.Pause(j.ID) {
		t.Fatal("Pause of a paused download = true, want false")
	}
}

// TestResumeDownloadsTheBuildThePausedDownloadChose verifies that resuming a paused download of a chosen build runs the same job
// under the same ID with that build, not the build that fits best, keeps it through the run, and that the download, which fails
// here since Hugging Face cannot be reached, can be resumed again.
func TestResumeDownloadsTheBuildThePausedDownloadChose(t *testing.T) {
	unreached(t)
	cfg := jobsProfile(t)
	e := New(cfg, nil, nil, nil, nil)
	chosen := Wanted{Repo: "vendor/model-a-GGUF", Paths: []string{"model-a-Q8_0.gguf"}}
	began := time.Now().Add(-time.Minute)
	e.mu.Lock()
	e.jobs = append(e.jobs, &Job{ID: "job-a", Kind: Download, Title: chosen.Repo, Model: chosen.Repo, State: Paused, Phase: "Paused",
		Started: began, Ended: time.Now(), wanted: chosen, runs: 1})
	e.mu.Unlock()
	resumed, err := e.Resume(cfg, "job-a")
	if err != nil {
		t.Fatalf("Resume of a paused download: %v", err)
	}
	if resumed.ID != "job-a" || resumed.State != Running || resumed.Kind != Download || resumed.Phase != "" || !resumed.Ended.IsZero() {
		t.Fatalf("resumed job = %+v, want job-a running again as a download", resumed)
	}
	if resumed.wanted.Repo != chosen.Repo || !slices.Equal(resumed.wanted.Paths, chosen.Paths) {
		t.Fatalf("resumed download wants %+v, want the chosen build %+v", resumed.wanted, chosen)
	}
	if n := len(e.Jobs()); n != 1 {
		t.Fatalf("Resume left %d jobs, want the one job it resumed", n)
	}
	got := ended(t, e, "job-a")
	if got.State != Failed || !strings.Contains(got.Error, "Hugging Face") {
		t.Fatalf("resumed download without Hugging Face = %+v, want it failed on reaching Hugging Face", got)
	}
	if !got.Started.Equal(began) || got.wanted.Repo != chosen.Repo || !slices.Equal(got.wanted.Paths, chosen.Paths) || !got.Resumable() {
		t.Fatalf("failed download = %+v, want its first start and the chosen build kept, and resumable", got)
	}
	again, err := e.Resume(cfg, "job-a")
	if err != nil || again.ID != "job-a" || !slices.Equal(again.wanted.Paths, chosen.Paths) {
		t.Fatalf("Resume of the failed download = %+v, %v, want job-a again with the chosen build", again, err)
	}
	ended(t, e, "job-a")
}

// TestResumeRefusesWhatItCannotStartAgain verifies that Resume answers ErrGone for a job the process does not hold, refuses a running
// and a done job, and starts a failed check again.
func TestResumeRefusesWhatItCannotStartAgain(t *testing.T) {
	cfg := jobsProfile(t)
	e := New(cfg, nil, nil, nil, nil)
	if _, err := e.Resume(cfg, "job-gone"); !errors.Is(err, ErrGone) {
		t.Fatalf("Resume of an unknown job = %v, want ErrGone", err)
	}
	releasing := make(chan struct{})
	running := e.start(&Job{Kind: Check, Title: "model-a", Model: "model-a"}, func(context.Context, func(func(*Job))) error {
		<-releasing
		return nil
	})
	if _, err := e.Resume(cfg, running.ID); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("Resume of a running job = %v, want it refused as still running", err)
	}
	close(releasing)
	ended(t, e, running.ID)
	if _, err := e.Resume(cfg, running.ID); err == nil || !strings.Contains(err.Error(), "is done") {
		t.Fatalf("Resume of a done job = %v, want it refused as done", err)
	}
	failed := e.Check("model-a")
	if got := ended(t, e, failed.ID); got.State != Failed || !got.Resumable() {
		t.Fatalf("check of a model icebath did not download = %+v, want failed and resumable", got)
	}
	retried, err := e.Resume(cfg, failed.ID)
	if err != nil || retried.ID != failed.ID || retried.State != Running {
		t.Fatalf("Resume of the failed check = %+v, %v, want it running again under its ID", retried, err)
	}
	if got := ended(t, e, failed.ID); got.State != Failed || !strings.Contains(got.Error, "was not downloaded by icebath") {
		t.Fatalf("check run again = %+v, want it failed for the same reason", got)
	}
}

// TestStartKeepsPausedJobsAndDropsOldEndedOnes verifies that a new job drops jobs that ended more than an hour ago, apart from a paused
// job, which waits for Resume.
func TestStartKeepsPausedJobsAndDropsOldEndedOnes(t *testing.T) {
	e := New(jobsProfile(t), nil, nil, nil, nil)
	long := time.Now().Add(-2 * time.Hour)
	e.mu.Lock()
	e.jobs = append(e.jobs,
		&Job{ID: "job-paused", Kind: Download, Model: "vendor/model-a-GGUF", State: Paused, Ended: long,
			wanted: Wanted{Repo: "vendor/model-a-GGUF"}},
		&Job{ID: "job-failed", Kind: Check, Model: "model-a", State: Failed, Ended: long},
		&Job{ID: "job-done", Kind: Check, Model: "model-a", State: Done, Ended: long})
	e.mu.Unlock()
	j := e.start(&Job{Kind: Check, Title: "model-b", Model: "model-b"}, func(context.Context, func(func(*Job))) error { return nil })
	ended(t, e, j.ID)
	var ids []string
	for _, kept := range e.Jobs() {
		ids = append(ids, kept.ID)
	}
	if !slices.Equal(ids, []string{"job-paused", j.ID}) {
		t.Fatalf("jobs after a new start = %v, want the paused job and the new one", ids)
	}
}
