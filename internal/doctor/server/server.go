package server

import (
	"context"
	"errors"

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
}

// Mounts the service of the doctor, and answers the verbs /doctor runs on it
func Register(host *server.Server, cfg *config.Config, dr *doctor.Doctor) *Verbs {
	host.Register(&service{config: cfg, doctor: dr})
	return &Verbs{doctor: dr}
}

func (s *service) Mount(services *connect.Server) {
	doctorv1connect.RegisterDoctorServiceHandler(services, s)
}

func (s *service) Checks(ctx context.Context, request *doctorv1.ChecksRequest) (*doctorv1.ChecksResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	plan, err := s.doctor.Plan(cfg, doctor.Ask{Only: request.GetOnly(), Live: request.GetLive(), Offline: request.GetOffline()})
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return planned(lang.Of(ctx), plan), nil
}

// The areas of the report and the checks of a plan as the service answers them, their titles in the language of the request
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
		Reach: reaches[check.Reach]}
}

var reaches = map[doctor.Reach]doctorv1.Reach{doctor.Local: doctorv1.Reach_REACH_LOCAL, doctor.Online: doctorv1.Reach_REACH_ONLINE,
	doctor.Live: doctorv1.Reach_REACH_LIVE}

var statuses = map[doctor.Status]doctorv1.Status{doctor.Good: doctorv1.Status_STATUS_GOOD, doctor.Note: doctorv1.Status_STATUS_NOTE,
	doctor.Warn: doctorv1.Status_STATUS_WARN, doctor.Fail: doctorv1.Status_STATUS_FAIL}

// Runs the checks the request picks, sending the plan first, the result of each check as it finishes, and what the run came to last. A
// person who leaves ends the run, and every check still going with it
func (s *service) Run(ctx context.Context, request *doctorv1.RunRequest, stream doctorv1connect.DoctorServiceRunServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	ask := doctor.Ask{Only: request.GetOnly(), Live: request.GetLive(), Offline: request.GetOffline(), Repair: request.GetRepair(),
		Finding: request.GetFinding()}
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
			// Nobody reads the rest, so the checks still going end
			stop()
		}
	})
	switch {
	case sent != nil:
		return sent
	case err != nil && !errors.Is(err, context.Canceled):
		return err
	case err != nil:
		return connect.NewError(connect.CodeCanceled, "The checks were stopped before they finished.")
	}
	return stream.Send(&doctorv1.RunResponse{Kind: &doctorv1.RunResponse_Summary{Summary: summed(summary)}})
}

// The result of a check as the service answers it
func resulted(l *lang.Language, result doctor.Result) *doctorv1.Result {
	out := &doctorv1.Result{Check: checked(l, result.Check), Took: result.Took.Milliseconds()}
	for _, finding := range result.Findings {
		out.Findings = append(out.Findings, &doctorv1.Finding{Status: statuses[finding.Status], Text: finding.Text, Detail: finding.Detail,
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

// What a run came to as the service answers it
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
	if err := s.doctor.Dismiss(cfg, request.GetRef(), request.GetRestore()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return &doctorv1.DismissResponse{}, nil
}
