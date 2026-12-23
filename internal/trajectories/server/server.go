package server

import (
	"context"
	"errors"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	trajectoriesconfig "github.com/lotekrelay/icebath/v2/internal/trajectories/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	trajectoriesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/trajectories/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/trajectories/v1/trajectoriesv1connect"
)

type service struct {
	config       *config.Config
	trajectories *trajectories.Trajectories

	// Answers of the requests that carried a request ID, one Receipts for each call that takes one
	uploads             server.Receipts[*trajectoriesv1.UploadResponse]
	compressed, resumed server.Receipts[*trajectoriesv1.JobResponse]
	stops, removals     server.Receipts[*trajectoriesv1.ChangeResponse]
}

// Register mounts the Trajectories Connect service and returns the /trajectory slash handler.
func Register(host *server.Server, cfg *config.Config, tj *trajectories.Trajectories) *Verbs {
	host.Register(&service{config: cfg, trajectories: tj})
	return &Verbs{trajectories: tj}
}

func (s *service) Mount(services *connect.Server) {
	trajectoriesv1connect.RegisterTrajectoriesServiceHandler(services, s)
}

// refused maps trajectories errors to Connect error codes.
func refused(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	if _, ok := errors.AsType[*trajectories.StateError](err); ok {
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	switch {
	case errors.Is(err, trajectories.ErrNoJob):
		return connect.NewError(connect.CodeNotFound, err.Error())
	case errors.Is(err, trajectories.ErrDown):
		return connect.NewError(connect.CodeUnavailable, err.Error())
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

// watchEvery is how often Watch reads the jobs again while the file system does not tell it reliably when a job another process runs
// saves its record.
const watchEvery = 2 * time.Second

// Watch sends every job of the profile, then listed, then each job that changed and the ID of each job removed: when this process
// starts, saves, ends or removes a job, and when the file system says a job record changed, which a job another process runs does.
func (s *service) Watch(ctx context.Context, request *trajectoriesv1.JobsRequest, out trajectoriesv1connect.TrajectoriesServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	wake := make(chan struct{}, 1)
	defer s.trajectories.Listen(func(profile string) {
		if profile != cfg.Profile() {
			return
		}
		select {
		case wake <- struct{}{}:
		default:
		}
	})()
	records := fsx.NewWatch()
	defer records.Close()
	sent := map[string]*trajectoriesv1.Job{}
	listed := false
	for {
		jobs := s.trajectories.Jobs(cfg)
		held := map[string]bool{}
		paths := []string{trajectories.JobsFolder(cfg)}
		for _, job := range jobs {
			held[job.ID] = true
			paths = append(paths, job.Record())
			told := s.protoJob(cfg, job)
			if before, ok := sent[job.ID]; ok && proto.Equal(before, told) {
				continue
			}
			if err := out.Send(&trajectoriesv1.WatchJobsResponse{Event: &trajectoriesv1.WatchJobsResponse_Job{Job: told}}); err != nil {
				return err
			}
			sent[job.ID] = told
		}
		for id := range sent {
			if held[id] {
				continue
			}
			if err := out.Send(&trajectoriesv1.WatchJobsResponse{Event: &trajectoriesv1.WatchJobsResponse_Removed{Removed: id}}); err != nil {
				return err
			}
			delete(sent, id)
		}
		if !listed {
			if err := out.Send(&trajectoriesv1.WatchJobsResponse{Event: &trajectoriesv1.WatchJobsResponse_Listed{Listed: true}}); err != nil {
				return err
			}
			listed = true
		}
		records.Set(paths...)
		var timer *time.Timer
		var tick <-chan time.Time
		if !records.Trusted() {
			timer = time.NewTimer(watchEvery)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-records.Changed():
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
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

// protoJob converts an internal Job into its protobuf representation.
func (s *service) protoJob(cfg *config.Config, job *trajectories.Job) *trajectoriesv1.Job {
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

func (s *service) Files(ctx context.Context, request *trajectoriesv1.FilesRequest) (*trajectoriesv1.FilesResponse, error) {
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

func (s *service) Save(ctx context.Context, request *trajectoriesv1.SaveRequest) (*trajectoriesv1.ChangeResponse, error) {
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

// save enables or disables automatic trajectory saving and returns a status message.
func save(cfg *config.Config, on bool) (string, error) {
	if err := cfg.Change(trajectoriesconfig.Save, on); err != nil {
		return "", errors.New("Failed to update trajectory saving setting: " + err.Error())
	}
	if on {
		return "Trajectory saving enabled. Future replies will be saved in " + trajectories.Folder(cfg) + ".", nil
	}
	return "Trajectory saving disabled. Existing files remain in " + trajectories.Folder(cfg) + ".", nil
}

func (s *service) Upload(ctx context.Context, request *trajectoriesv1.UploadRequest) (*trajectoriesv1.UploadResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.uploads.Once(ctx, cfg.Profile()+"\x00"+request.GetPath(), key, func() (*trajectoriesv1.UploadResponse, error) {
		// An upload a request with a request ID started finishes when its caller leaves, so the request sent again gets its answer.
		ctx := ctx
		if key != "" {
			ctx = context.WithoutCancel(ctx)
		}
		said, sent, err := s.trajectories.Upload(ctx, cfg, request.GetPath(), request.GetPublic(), request.GetToken())
		if err != nil {
			return nil, refused(err)
		}
		return &trajectoriesv1.UploadResponse{Message: said, Sent: sent}, nil
	})
}

func (s *service) Compress(ctx context.Context, request *trajectoriesv1.CompressRequest) (*trajectoriesv1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.compressed.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*trajectoriesv1.JobResponse, error) {
		job, err := s.trajectories.Compress(cfg, optionsOf(request.GetOptions()))
		if err != nil {
			return nil, refused(err)
		}
		return &trajectoriesv1.JobResponse{Job: s.protoJob(cfg, job)}, nil
	})
}

func (s *service) Jobs(ctx context.Context, request *trajectoriesv1.JobsRequest) (*trajectoriesv1.JobsResponse, error) {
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

func (s *service) Job(ctx context.Context, request *trajectoriesv1.JobRequest) (*trajectoriesv1.JobResponse, error) {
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

func (s *service) Stop(ctx context.Context, request *trajectoriesv1.StopRequest) (*trajectoriesv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := cfg.Profile() + "\x00" + request.GetId()
	return s.stops.Once(ctx, scope, request.GetRequestId(), func() (*trajectoriesv1.ChangeResponse, error) {
		said, err := s.trajectories.Stop(cfg, request.GetId())
		if err != nil {
			return nil, refused(err)
		}
		return &trajectoriesv1.ChangeResponse{Message: said}, nil
	})
}

func (s *service) Continue(ctx context.Context, request *trajectoriesv1.ContinueRequest) (*trajectoriesv1.JobResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := cfg.Profile() + "\x00" + request.GetId()
	return s.resumed.Once(ctx, scope, request.GetRequestId(), func() (*trajectoriesv1.JobResponse, error) {
		job, err := s.trajectories.Continue(cfg, request.GetId())
		if err != nil {
			return nil, refused(err)
		}
		return &trajectoriesv1.JobResponse{Job: s.protoJob(cfg, job)}, nil
	})
}

func (s *service) Remove(ctx context.Context, request *trajectoriesv1.RemoveRequest) (*trajectoriesv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := cfg.Profile() + "\x00" + request.GetId()
	return s.removals.Once(ctx, scope, request.GetRequestId(), func() (*trajectoriesv1.ChangeResponse, error) {
		said, err := s.trajectories.Remove(cfg, request.GetId())
		if err != nil {
			return nil, refused(err)
		}
		return &trajectoriesv1.ChangeResponse{Message: said}, nil
	})
}
