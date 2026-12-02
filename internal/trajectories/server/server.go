package server

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	trajectoriesconfig "github.com/nickheyer/icebath/v2/internal/trajectories/config"
	trajectoriesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/trajectories/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/trajectories/v1/trajectoriesv1connect"
)

type service struct {
	config       *config.Config
	trajectories *trajectories.Trajectories
}

// Serves the trajectories to the screens and other programs, and gives back the words of /trajectory for the chats
func Register(host *server.Server, cfg *config.Config, tj *trajectories.Trajectories) *Verbs {
	host.Register(service{config: cfg, trajectories: tj})
	return &Verbs{trajectories: tj}
}

func (s service) Mount(services *connect.Server) {
	trajectoriesv1connect.RegisterTrajectoriesServiceHandler(services, s)
}

// A refusal as the screens show it: no compression of the id as not found, the service down as unavailable, anything else as an argument
// that can't be
func refused(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	switch {
	case errors.Is(err, trajectories.ErrNoJob):
		return connect.NewError(connect.CodeNotFound, err.Error())
	case errors.Is(err, trajectories.ErrDown):
		return connect.NewError(connect.CodeUnavailable, err.Error())
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

func protoOptions(o trajectories.Options) *trajectoriesv1.CompressOptions {
	return &trajectoriesv1.CompressOptions{Input: o.Input, Output: o.Output, Tokenizer: o.Tokenizer, Target: int32(o.Target),
		Summary: int32(o.Summary), Sample: o.Sample, Seed: o.Seed, Dry: o.Dry, Model: o.Model}
}

func optionsOf(o *trajectoriesv1.CompressOptions) trajectories.Options {
	return trajectories.Options{Input: o.GetInput(), Output: o.GetOutput(), Tokenizer: o.GetTokenizer(), Target: int(o.GetTarget()),
		Summary: int(o.GetSummary()), Sample: o.GetSample(), Seed: o.GetSeed(), Dry: o.GetDry(), Model: o.GetModel()}
}

// The compression as the screens show it
func (s service) protoJob(cfg *config.Config, job *trajectories.Job) *trajectoriesv1.Job {
	out := &trajectoriesv1.Job{Id: job.ID, Options: protoOptions(job.Options), State: job.State, Started: stamp(job.Started),
		Ended: stamp(job.Ended), Reason: job.Reason, Total: int32(job.Total), Done: int32(job.Done), Compressed: int32(job.Compressed),
		Skipped: int32(job.Skipped), Failed: int32(job.Failed), Timeouts: int32(job.Timeouts), InFlight: int32(job.Flight),
		Summaries: int32(job.Calls), Output: job.Output, MetricsFile: job.MetricsFile, Here: s.trajectories.Here(cfg, job.ID)}
	if a := job.Totals; a != nil {
		ratios, saved := a.Spread()
		out.Metrics = &trajectoriesv1.Metrics{Total: int32(a.Total), Compressed: int32(a.Compressed), Skipped: int32(a.Skipped),
			OverLimit: int32(a.OverLimit), Failed: int32(a.Failed), TokensBefore: a.TokensBefore, TokensAfter: a.TokensAfter,
			TokensSaved: a.TokensSaved, Ratio: a.Ratio(), TurnsBefore: a.TurnsBefore, TurnsAfter: a.TurnsAfter, TurnsRemoved: a.TurnsRemoved,
			AverageRatio: a.AverageRatio(), AverageSaved: a.AverageSaved(), AverageRemoved: a.AverageRemoved(), Summaries: int32(a.Calls),
			SummaryErrors: int32(a.Errors), SuccessRate: a.SuccessRate(), DurationSeconds: a.Seconds, RatioMin: ratios[0], RatioMax: ratios[1],
			RatioMedian: ratios[2], SavedMin: int64(saved[0]), SavedMax: int64(saved[1]), SavedMedian: int64(saved[2])}
	}
	return out
}

func (s service) Files(ctx context.Context, request *trajectoriesv1.FilesRequest) (*trajectoriesv1.FilesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &trajectoriesv1.FilesResponse{Saving: trajectories.Saving(cfg), Folder: trajectories.Folder(cfg),
		Defaults: protoOptions(trajectories.Defaults(cfg))}
	for _, file := range s.trajectories.Kept(cfg) {
		listed, ok := trajectories.List(file)
		if !ok {
			continue
		}
		response.Files = append(response.Files, &trajectoriesv1.File{Path: listed.Path, Title: listed.Title, Kind: listed.Kind, Size: listed.Size,
			Lines: listed.Lines, Modified: stamp(listed.Modified), Name: listed.Name})
	}
	return response, nil
}

func (s service) Save(ctx context.Context, request *trajectoriesv1.SaveRequest) (*trajectoriesv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := save(cfg, request.GetOn())
	if err != nil {
		return nil, refused(err)
	}
	return &trajectoriesv1.ChangeResponse{Message: said}, nil
}

// Turns saving the trajectory of each session on or off for the profile; what a person is told of it
func save(cfg *config.Config, on bool) (string, error) {
	if err := cfg.Change(trajectoriesconfig.Save, on); err != nil {
		return "", errors.New("Saving trajectories was not changed: " + err.Error())
	}
	if on {
		return "Every session's trajectory is saved from now on, each time a reply ends, in " + trajectories.Folder(cfg) + ".", nil
	}
	return "Trajectories are no longer saved. Those saved stay in " + trajectories.Folder(cfg) + ".", nil
}

func (s service) Upload(ctx context.Context, request *trajectoriesv1.UploadRequest) (*trajectoriesv1.UploadResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, sent, err := s.trajectories.Upload(ctx, cfg, request.GetPath(), request.GetPublic(), request.GetToken())
	if err != nil {
		return nil, refused(err)
	}
	return &trajectoriesv1.UploadResponse{Message: said, Sent: sent}, nil
}

func (s service) Compress(ctx context.Context, request *trajectoriesv1.CompressRequest) (*trajectoriesv1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	job, err := s.trajectories.Compress(cfg, optionsOf(request.GetOptions()))
	if err != nil {
		return nil, refused(err)
	}
	return &trajectoriesv1.JobResponse{Job: s.protoJob(cfg, job)}, nil
}

func (s service) Jobs(ctx context.Context, request *trajectoriesv1.JobsRequest) (*trajectoriesv1.JobsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &trajectoriesv1.JobsResponse{}
	for _, job := range s.trajectories.Jobs(cfg) {
		response.Jobs = append(response.Jobs, s.protoJob(cfg, job))
	}
	return response, nil
}

func (s service) Job(ctx context.Context, request *trajectoriesv1.JobRequest) (*trajectoriesv1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	job, err := s.trajectories.Job(cfg, request.GetId())
	if err != nil {
		return nil, refused(err)
	}
	return &trajectoriesv1.JobResponse{Job: s.protoJob(cfg, job)}, nil
}

func (s service) Stop(ctx context.Context, request *trajectoriesv1.JobRequest) (*trajectoriesv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := s.trajectories.Stop(cfg, request.GetId())
	if err != nil {
		return nil, refused(err)
	}
	return &trajectoriesv1.ChangeResponse{Message: said}, nil
}

func (s service) Continue(ctx context.Context, request *trajectoriesv1.JobRequest) (*trajectoriesv1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	job, err := s.trajectories.Continue(cfg, request.GetId())
	if err != nil {
		return nil, refused(err)
	}
	return &trajectoriesv1.JobResponse{Job: s.protoJob(cfg, job)}, nil
}

func (s service) Remove(ctx context.Context, request *trajectoriesv1.JobRequest) (*trajectoriesv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := s.trajectories.Remove(cfg, request.GetId())
	if err != nil {
		return nil, refused(err)
	}
	return &trajectoriesv1.ChangeResponse{Message: said}, nil
}
