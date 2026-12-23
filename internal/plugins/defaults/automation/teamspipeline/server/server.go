package server

import (
	"context"
	"errors"
	"slices"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	pipelineconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/words"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	teamspipelinev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1/teamspipelinev1connect"
)

type service struct {
	config *config.Config
	teams  *pipeline.Pipeline
	// Answers of the requests that carried a request ID, one Receipts for each call that takes one
	ran       server.Receipts[*teamspipelinev1.JobResponse]
	kept      server.Receipts[*teamspipelinev1.SaidResponse]
	commanded server.Receipts[*teamspipelinev1.SaidResponse]
}

// lasting returns ctx without its cancellation when the request carries a request ID, so a request whose caller went away still
// finishes what it started and a repeat of it reads the answer.
func lasting(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

func Register(registry *server.Registry, cfg *config.Config, teams *pipeline.Pipeline) {
	registry.Register(&service{config: cfg, teams: teams})
}

func (s *service) Mount(services *connect.Server) {
	teamspipelinev1connect.RegisterTeamsPipelineServiceHandler(services, s)
}

// Reads lists the calls that only read the pipeline, which an agent process may make.
func (s *service) Reads() []string {
	return []string{teamspipelinev1connect.TeamsPipelineServiceStatusProcedure, teamspipelinev1connect.TeamsPipelineServiceJobsProcedure,
		teamspipelinev1connect.TeamsPipelineServiceJobProcedure, teamspipelinev1connect.TeamsPipelineServiceWatchProcedure}
}

// stamp converts t to a protobuf Timestamp, returning nil for zero times.
func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// Job converts a pipeline Job to its protobuf representation.
func Job(job pipeline.Job) *teamspipelinev1.Job {
	out := &teamspipelinev1.Job{Id: job.ID, Status: job.Status, MeetingId: job.Meeting.ID, Title: job.Meeting.Subject, JoinUrl: job.Meeting.JoinURL,
		Tries: int32(job.Tries), Next: stamp(job.Next), Created: stamp(job.Created), Updated: stamp(job.Updated), Strategy: job.Strategy,
		Error: job.Error, Start: stamp(job.Meeting.Start), End: stamp(job.Meeting.End), Participants: job.Meeting.Participants}
	if job.Summary != nil {
		out.Title, out.Summary = job.Summary.Title, job.Summary.Markdown(job.Meeting.ID)
	}
	places := make([]string, 0, len(job.Delivered))
	for place, said := range job.Delivered {
		places = append(places, place+": "+said)
	}
	slices.Sort(places)
	out.Delivered = places
	return out
}

// Standing converts a pipeline Standing to its protobuf representation.
func Standing(standing pipeline.Standing) *teamspipelinev1.Standing {
	out := &teamspipelinev1.Standing{Enabled: standing.Enabled, From: standing.Creds.From, Tenant: standing.Creds.Tenant,
		Client: standing.Creds.Client, Missing: standing.Missing, Notify: standing.Notify, Secret: standing.Secret, Resources: standing.Resources,
		Deliver: standing.Deliver, Jobs: map[string]int32{}, Problems: standing.Problems, Warnings: standing.Warnings, Running: standing.Running}
	for status, n := range standing.Jobs {
		out.Jobs[status] = int32(n)
	}
	for _, sub := range standing.Subscriptions {
		out.Subscriptions = append(out.Subscriptions, &teamspipelinev1.Subscription{Id: sub.ID, Resource: sub.Resource, Change: sub.Change,
			Status: sub.Status, Expires: stamp(sub.Expires), Renewed: stamp(sub.Renewed), LastNotice: stamp(sub.LastNotice)})
	}
	if standing.Newest != nil {
		out.Newest = Job(*standing.Newest)
	}
	return out
}

func (s *service) Status(ctx context.Context, request *teamspipelinev1.ProfileRequest) (*teamspipelinev1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	standing := s.teams.Standing(cfg)
	return &teamspipelinev1.StatusResponse{Standing: Standing(standing), Said: words.Said(standing)}, nil
}

func (s *service) Jobs(ctx context.Context, request *teamspipelinev1.JobsRequest) (*teamspipelinev1.JobsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	jobs, err := jobsOf(cfg, request)
	if err != nil {
		return nil, err
	}
	return &teamspipelinev1.JobsResponse{Jobs: jobs}, nil
}

// jobsOf reads the jobs request asks for, refusing a status no job can have with InvalidArgument.
func jobsOf(cfg *config.Config, request *teamspipelinev1.JobsRequest) ([]*teamspipelinev1.Job, error) {
	if err := pipeline.CheckStatuses(request.GetStatuses()); err != nil {
		return nil, server.Refuse(connect.CodeInvalidArgument, err)
	}
	jobs, err := pipeline.Jobs(cfg, request.GetStatuses(), int(request.GetLimit()))
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	out := make([]*teamspipelinev1.Job, 0, len(jobs))
	for _, job := range jobs {
		out = append(out, Job(job))
	}
	return out, nil
}

func (s *service) Job(ctx context.Context, request *teamspipelinev1.JobRequest) (*teamspipelinev1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	job, err := pipeline.Summarized(cfg, request.GetId())
	if err != nil {
		return nil, server.Refuse(connect.CodeNotFound, err)
	}
	return &teamspipelinev1.JobResponse{Job: Job(job)}, nil
}

func (s *service) Run(ctx context.Context, request *teamspipelinev1.RunRequest) (*teamspipelinev1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.ran.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), id, func() (*teamspipelinev1.JobResponse, error) {
		job, err := pipeline.Retried(cfg, request.GetId())
		if err != nil {
			return nil, server.Refuse(connect.CodeNotFound, err)
		}
		ctx, cancel := context.WithTimeout(lasting(ctx, id), pipeline.RunLimit)
		defer cancel()
		ran, err := s.teams.Run(ctx, cfg, job.ID, request.GetForce())
		if err != nil && ran.ID == "" {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		msg := "Meeting summarized."
		if err != nil {
			msg = err.Error()
		}
		return &teamspipelinev1.JobResponse{Job: Job(ran), Said: msg}, nil
	})
}

func (s *service) Switch(ctx context.Context, request *teamspipelinev1.SwitchRequest) (*teamspipelinev1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// Turning meeting summaries on sends every Teams transcript to the summary model and runs the pipeline on them unattended, which a
	// ConfigService write of the same switch needs CanLower for. Turning it off takes nothing away.
	if request.GetOn() {
		if err := server.Demand(ctx, server.CanLower, "Turning Teams meeting summaries on"); err != nil {
			return nil, err
		}
	}
	if err := cfg.Set(pipelineconfig.Enabled, request.GetOn()); err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	msg := "Teams meeting summaries disabled."
	if request.GetOn() {
		msg = "Teams meeting summaries enabled. Transcripts will be sent to the meeting-summary helper model."
	}
	return &teamspipelinev1.StatusResponse{Standing: Standing(s.teams.Standing(cfg)), Said: msg}, nil
}

func (s *service) Maintain(ctx context.Context, request *teamspipelinev1.MaintainRequest) (*teamspipelinev1.SaidResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.kept.Once(ctx, cfg.Profile(), id, func() (*teamspipelinev1.SaidResponse, error) {
		upkept, err := s.teams.Maintain(lasting(ctx, id), cfg, false)
		if err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		return &teamspipelinev1.SaidResponse{Said: words.Upkept(upkept, false)}, nil
	})
}

// Command executes /teams-pipeline words for a client, as a local session runs them.
func (s *service) Command(ctx context.Context, request *teamspipelinev1.CommandRequest) (*teamspipelinev1.SaidResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.commanded.Once(ctx, cfg.Profile(), id, func() (*teamspipelinev1.SaidResponse, error) {
		output, err := words.Run(lasting(ctx, id), s.teams, cfg, request.GetLine(), surface.Local)
		if _, refused := errors.AsType[*connect.Error](err); refused {
			// A refusal of the caller's standing (server.Demand) keeps its own code and words.
			return nil, err
		}
		if err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		return &teamspipelinev1.SaidResponse{Said: output}, nil
	})
}
