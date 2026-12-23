package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	pipelineconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	teamspipelinev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1/teamspipelinev1connect"
)

// served builds the Teams pipeline service on a fresh settings folder with the default profile active, and returns its profile config
// and an in-process client.
func served(t *testing.T) (*config.Config, teamspipelinev1connect.TeamsPipelineServiceClient) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	pipelineconfig.Register(cfg)
	graphs := msgraph.New(cfg, nil)
	host := runner.New(cfg, nil, &sessions.Registry{}, nil)
	t.Cleanup(func() { host.Close() })
	srv := server.New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	Register(&srv.Registry, cfg, pipeline.New(cfg, host, nil, &graphs.Registry, pipeline.Helpers{}))
	return cfg.In("default"), teamspipelinev1connect.NewTeamsPipelineServiceClient(client.InProcess(srv.Services,
		client.NewIdentity("default")))
}

// kept adds jobs to the profile's pipeline state, as the icebath process that receives a meeting notification does.
func kept(t *testing.T, cfg *config.Config, jobs ...*pipeline.Job) {
	t.Helper()
	if err := pipeline.Update(t.Context(), cfg, func(state *pipeline.State) error {
		for _, job := range jobs {
			state.Jobs[job.ID] = job
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestEmptyIDsReadTheLatestSummaryAndRefuseWhenNone verifies that Job without an ID answers the latest summarized meeting, and that Job
// and Run without an ID say why with NotFound when no meeting qualifies.
func TestEmptyIDsReadTheLatestSummaryAndRefuseWhenNone(t *testing.T) {
	cfg, rpc := served(t)
	if _, err := rpc.Run(t.Context(), &teamspipelinev1.RunRequest{}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Run with no failed meeting = %v, want NotFound", err)
	}
	if _, err := rpc.Job(t.Context(), &teamspipelinev1.JobRequest{}); connect.CodeOf(err) != connect.CodeNotFound {
		t.Errorf("Job with no summary = %v, want NotFound", err)
	}
	now := time.Now().UTC()
	kept(t, cfg, &pipeline.Job{ID: "older", Status: pipeline.Completed, Updated: now.Add(-time.Hour), Meeting: pipeline.Meeting{ID: "m1"}},
		&pipeline.Job{ID: "newer", Status: pipeline.Completed, Updated: now, Meeting: pipeline.Meeting{ID: "m2"}})
	answer, err := rpc.Job(t.Context(), &teamspipelinev1.JobRequest{})
	if err != nil || answer.GetJob().GetId() != "newer" {
		t.Errorf("Job without an ID = %v, %v, want the latest summary", answer.GetJob(), err)
	}
}

// TestJobsRefusesAStatusNoJobCanHave verifies that Jobs and Watch refuse a misspelt status with InvalidArgument instead of answering no
// jobs, and that a known one lists its jobs.
func TestJobsRefusesAStatusNoJobCanHave(t *testing.T) {
	cfg, rpc := served(t)
	kept(t, cfg, &pipeline.Job{ID: "done", Status: pipeline.Completed, Updated: time.Now().UTC(), Meeting: pipeline.Meeting{ID: "m1"}})
	if _, err := rpc.Jobs(t.Context(), &teamspipelinev1.JobsRequest{Statuses: []string{"complete"}}); connect.CodeOf(err) !=
		connect.CodeInvalidArgument {
		t.Errorf("Jobs(complete) = %v, want InvalidArgument", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := rpc.Watch(ctx, &teamspipelinev1.JobsRequest{Statuses: []string{"complete"}})
	if err == nil {
		defer stream.Close()
		_, err = stream.Receive()
	}
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("Watch(complete) = %v, want InvalidArgument", err)
	}
	answer, err := rpc.Jobs(t.Context(), &teamspipelinev1.JobsRequest{Statuses: []string{pipeline.Completed}})
	if err != nil || len(answer.GetJobs()) != 1 || answer.GetJobs()[0].GetId() != "done" {
		t.Errorf("Jobs(completed) = %v, %v, want the completed job", answer.GetJobs(), err)
	}
}

// TestWatchSendsTheStandingAndJobsOnceEachTimeTheyChange verifies that Watch sends the pipeline at once and again after each change of
// its jobs, and sends nothing for a write that changes nothing.
func TestWatchSendsTheStandingAndJobsOnceEachTimeTheyChange(t *testing.T) {
	cfg, rpc := served(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	stream, err := rpc.Watch(ctx, &teamspipelinev1.JobsRequest{Statuses: []string{pipeline.Failed}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	ids := func(answer *teamspipelinev1.WatchResponse) []string {
		var out []string
		for _, job := range answer.GetJobs() {
			out = append(out, job.GetId())
		}
		return out
	}
	first, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if len(first.GetJobs()) != 0 || first.GetStanding().GetNewest() != nil {
		t.Fatalf("first Watch answer = %v, want no jobs", first)
	}
	now := time.Now().UTC()
	kept(t, cfg, &pipeline.Job{ID: "first", Status: pipeline.Failed, Updated: now.Add(-time.Hour), Meeting: pipeline.Meeting{ID: "m1"}})
	second, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(second); !slices.Equal(got, []string{"first"}) || second.GetStanding().GetJobs()[pipeline.Failed] != 1 ||
		second.GetStanding().GetNewest().GetId() != "first" {
		t.Fatalf("second Watch answer = %v, want the failed job first", second)
	}
	// A write that changes nothing sends nothing, so the next answer is the next job.
	kept(t, cfg)
	time.Sleep(3 * time.Second)
	kept(t, cfg, &pipeline.Job{ID: "second", Status: pipeline.Failed, Updated: now, Meeting: pipeline.Meeting{ID: "m2"}})
	third, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(third); !slices.Equal(got, []string{"second", "first"}) {
		t.Fatalf("third Watch answer lists %v, want [second first] (an unchanged answer was sent again)", got)
	}
}
