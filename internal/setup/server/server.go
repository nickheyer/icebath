package server

import (
	"context"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/setup"
	"github.com/nickheyer/icebath/v2/pkg/firstrun"
	setupv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/setup/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
)

type service struct {
	config *config.Config
	setup  *setup.Setup
}

func Register(host *server.Server, cfg *config.Config, st *setup.Setup) {
	host.Register(&service{config: cfg, setup: st})
}

func (s *service) Mount(services *connect.Server) {
	setupv1connect.RegisterSetupServiceHandler(services, s)
}

func (s *service) Plan(ctx context.Context, request *setupv1.PlanRequest) (*setupv1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return answer(s.setup.Standing(ctx, cfg)), nil
}

func (s *service) Mark(ctx context.Context, request *setupv1.MarkRequest) (*setupv1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	steps, progress, err := s.setup.Mark(ctx, cfg, request.GetMark(), request.GetAbout())
	if err != nil {
		return nil, server.Refuse(connect.CodeInvalidArgument, err)
	}
	return answer(steps, progress), nil
}

func (s *service) Prove(ctx context.Context, request *setupv1.ProveRequest) (*setupv1.ProveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	proof, err := s.setup.Prove(ctx, cfg, request.GetStep())
	if err != nil && proof.Said == "" {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &setupv1.ProveResponse{Worked: proof.Worked, Said: proof.Said}, nil
}

func (s *service) Blank(ctx context.Context, request *setupv1.BlankRequest) (*setupv1.BlankResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &setupv1.BlankResponse{}
	if request.GetApply() {
		said, err := s.setup.Blankout(ctx, cfg)
		if err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		response.Said = said
	}
	for _, blank := range s.setup.Blanks(cfg) {
		response.Blanks = append(response.Blanks, &setupv1.Blanked{Key: blank.Key, Title: blank.Title, Said: blank.Said,
			Already: blank.Held(cfg)})
	}
	return response, nil
}

// answer converts setup steps and progress into the protobuf response.
func answer(steps []firstrun.Step, progress firstrun.Progress) *setupv1.PlanResponse {
	response := &setupv1.PlanResponse{Progress: &setupv1.Progress{Way: progress.Way, At: progress.At, Skipped: progress.Skipped,
		Gone: progress.Gone, Proved: progress.Proved}}
	if !progress.Started.IsZero() {
		response.Progress.Started = timestamppb.New(progress.Started)
	}
	if !progress.Finished.IsZero() {
		response.Progress.Finished = timestamppb.New(progress.Finished)
	}
	for _, step := range steps {
		found := step.Found
		response.Steps = append(response.Steps, &setupv1.Step{Id: step.ID, Title: step.Title, About: step.About, Order: int32(step.Order),
			Needed: step.Needed, First: step.First, Ways: step.Ways, Setting: step.Setting, Area: step.Area, Slash: step.Slash,
			Here: step.Here, Proves: step.Proves, Found: &setupv1.Found{Done: found.Done, Lacks: found.Lacks, Absent: found.Absent,
				Said: found.Said, Offers: found.Offers}})
	}
	return response
}
