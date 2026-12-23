package server

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/server"
	doctorv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

type service struct {
	config *config.Config
	doctor *doctor.Doctor
	// clients asks the calling window's client program for its own checks (client.go)
	clients *clients

	// Answers of the requests that carried a request ID, one Receipts for each call that takes one
	dismissed server.Receipts[*doctorv1.DismissResponse]
	answered  server.Receipts[*doctorv1.AnswerResponse]
}

// Register mounts DoctorService and DoctorClientService and returns the Verbs slash-command handler.
func Register(host *server.Server, cfg *config.Config, dr *doctor.Doctor) *Verbs {
	asked := &clients{doctor: dr, hub: host.Windows}
	host.Register(&service{config: cfg, doctor: dr, clients: asked})
	return &Verbs{doctor: dr, clients: asked}
}

func (s *service) Mount(services *connect.Server) {
	doctorv1connect.RegisterDoctorServiceHandler(services, s)
	doctorv1connect.RegisterDoctorClientServiceHandler(services, s)
}

func (s *service) Checks(ctx context.Context, request *doctorv1.ChecksRequest) (*doctorv1.ChecksResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	plan, err := s.doctor.Plan(cfg, s.clients.join(ctx, cfg, doctor.Ask{Only: request.GetOnly(), Live: request.GetLive(),
		Offline: request.GetOffline()}))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return doctor.Planned(lang.Of(ctx), plan), nil
}

// Run streams the check plan, incremental check results, and final summary, stopping checks if the client disconnects.
func (s *service) Run(ctx context.Context, request *doctorv1.RunRequest, stream doctorv1connect.DoctorServiceRunServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	ask := s.clients.join(ctx, cfg, doctor.Ask{Only: request.GetOnly(), Live: request.GetLive(), Offline: request.GetOffline(),
		Repair: request.GetRepair(), Finding: request.GetFinding()})
	plan, err := s.doctor.Plan(cfg, ask)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	if err := stream.Send(&doctorv1.RunResponse{Kind: &doctorv1.RunResponse_Plan{Plan: doctor.Planned(lang.Of(ctx), plan)}}); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var sent error
	summary, err := s.doctor.Run(ctx, cfg, ask, func(result doctor.Result) {
		if sent != nil {
			return
		}
		if sent = stream.Send(&doctorv1.RunResponse{Kind: &doctorv1.RunResponse_Result{Result: doctor.Resulted(lang.Of(ctx), result)}}); sent != nil {
			// Cancel remaining checks if the client stops reading.
			stop()
		}
	})
	switch {
	case sent != nil:
		return sent
	case err != nil && !errors.Is(err, context.Canceled):
		return err
	case err != nil:
		return connect.NewError(connect.CodeCanceled, "Checks stopped before completion.")
	}
	return stream.Send(&doctorv1.RunResponse{Kind: &doctorv1.RunResponse_Summary{Summary: summed(summary)}})
}

// summed converts a doctor.Summary to protobuf.
func summed(summary doctor.Summary) *doctorv1.Summary {
	return &doctorv1.Summary{Checks: int32(summary.Checks), Good: int32(summary.Good), Notes: int32(summary.Notes),
		Warnings: int32(summary.Warnings), Failures: int32(summary.Failures), Repaired: int32(summary.Repaired),
		Unrepaired: int32(summary.Unrepaired), Dismissed: int32(summary.Dismissed), Repairable: int32(summary.Repairable),
		Fixes: summary.Fixes, Took: summary.Took.Milliseconds()}
}

func (s *service) Dismiss(ctx context.Context, request *doctorv1.DismissRequest) (*doctorv1.DismissResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.dismissed.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*doctorv1.DismissResponse, error) {
		if err := s.doctor.Dismiss(cfg, request.GetRef(), request.GetRestore(), s.clients.join(ctx, cfg, doctor.Ask{})); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		return &doctorv1.DismissResponse{}, nil
	})
}
