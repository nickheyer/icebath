package server

import (
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/server"
	doctorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

type service struct {
	config *config.Config
	doctor *doctor.Doctor
	// windows queries the calling window for its local terminal checks (window.go).
	windows *windows
}

// Register mounts DoctorService and DoctorWindowService and returns the Verbs slash-command handler.
func Register(host *server.Server, cfg *config.Config, dr *doctor.Doctor) *Verbs {
	asked := &windows{doctor: dr}
	host.Register(&service{config: cfg, doctor: dr, windows: asked})
	return &Verbs{doctor: dr, windows: asked}
}

func (s *service) Mount(services *connect.Server) {
	doctorv1connect.RegisterDoctorServiceHandler(services, s)
	doctorv1connect.RegisterDoctorWindowServiceHandler(services, s)
}

func (s *service) Checks(ctx context.Context, request *doctorv1.ChecksRequest) (*doctorv1.ChecksResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	plan, err := s.doctor.Plan(cfg, s.windows.join(ctx, cfg, doctor.Ask{Only: request.GetOnly(), Live: request.GetLive(),
		Offline: request.GetOffline()}))
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return planned(lang.Of(ctx), plan), nil
}

// planned converts report areas and check definitions to protobuf using localized titles.
func planned(l *lang.Language, plan []doctor.Check) *doctorv1.ChecksResponse {
	response := &doctorv1.ChecksResponse{}
	for _, area := range doctor.Areas() {
		response.Areas = append(response.Areas, &doctorv1.Area{Id: string(area.ID), Title: l.Copy("area:"+string(area.ID)+":title", area.Title)})
	}
	for _, check := range plan {
		response.Checks = append(response.Checks, checked(l, check))
	}
	return response
}

func checked(l *lang.Language, check doctor.Check) *doctorv1.Check {
	return &doctorv1.Check{Name: check.Name, Title: l.Copy("check:"+check.Name+":title", check.Title), Area: string(check.Area),
		Reach: reaches()[check.Reach], Window: check.Window, Order: int32(check.Order)}
}

var reaches = sync.OnceValue(func() map[doctor.Reach]doctorv1.Reach {
	return map[doctor.Reach]doctorv1.Reach{doctor.Local: doctorv1.Reach_REACH_LOCAL, doctor.Online: doctorv1.Reach_REACH_ONLINE,
		doctor.Live: doctorv1.Reach_REACH_LIVE}
})

var statuses = sync.OnceValue(func() map[doctor.Status]doctorv1.Status {
	return map[doctor.Status]doctorv1.Status{doctor.Good: doctorv1.Status_STATUS_GOOD, doctor.Note: doctorv1.Status_STATUS_NOTE,
		doctor.Warn: doctorv1.Status_STATUS_WARN, doctor.Fail: doctorv1.Status_STATUS_FAIL}
})

// Run streams the check plan, incremental check results, and final summary, stopping checks if the client disconnects.
func (s *service) Run(ctx context.Context, request *doctorv1.RunRequest, stream doctorv1connect.DoctorServiceRunServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	ask := s.windows.join(ctx, cfg, doctor.Ask{Only: request.GetOnly(), Live: request.GetLive(), Offline: request.GetOffline(),
		Repair: request.GetRepair(), Finding: request.GetFinding()})
	plan, err := s.doctor.Plan(cfg, ask)
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	if err := stream.Send(&doctorv1.RunResponse{Kind: &doctorv1.RunResponse_Plan{Plan: planned(lang.Of(ctx), plan)}}); err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var sent error
	summary, err := s.doctor.Run(ctx, cfg, ask, func(result doctor.Result) {
		if sent != nil {
			return
		}
		if sent = stream.Send(&doctorv1.RunResponse{Kind: &doctorv1.RunResponse_Result{Result: resulted(lang.Of(ctx), result)}}); sent != nil {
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

// resulted converts a doctor.Result to protobuf.
func resulted(l *lang.Language, result doctor.Result) *doctorv1.Result {
	out := &doctorv1.Result{Check: checked(l, result.Check), Took: result.Took.Milliseconds()}
	named := statuses()
	for _, finding := range result.Findings {
		out.Findings = append(out.Findings, &doctorv1.Finding{Status: named[finding.Status], Text: finding.Text, Detail: finding.Detail,
			Fix: finding.Fix, Repairable: finding.Repair != nil && finding.Status != doctor.Good, Ref: result.Check.Ref(finding),
			Dismissed: result.Dismissed(finding)})
	}
	for _, repaired := range result.Repairs {
		repair := &doctorv1.Repair{Ref: repaired.Finding, Said: repaired.Said}
		if repaired.Err != nil {
			repair.Error = repaired.Err.Error()
		}
		out.Repairs = append(out.Repairs, repair)
	}
	return out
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
	if err := s.doctor.Dismiss(cfg, request.GetRef(), request.GetRestore(), s.windows.join(ctx, cfg, doctor.Ask{})); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return &doctorv1.DismissResponse{}, nil
}
