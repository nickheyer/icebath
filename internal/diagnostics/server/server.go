package server

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/diagnostics"
	"github.com/lotekrelay/icebath/v2/internal/server"
	diagnosticsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/diagnostics/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/diagnostics/v1/diagnosticsv1connect"
)

type service struct {
	diagnostics *diagnostics.Diagnostics

	// Answers of the requests that carried a request ID, one Receipts for each call that takes one
	dumped   server.Receipts[*diagnosticsv1.HeapDumpResponse]
	profiled server.Receipts[*diagnosticsv1.CpuProfileResponse]
}

func Register(host *server.Server, di *diagnostics.Diagnostics) {
	host.Register(&service{diagnostics: di})
}

func (s *service) Mount(services *connect.Server) {
	diagnosticsv1connect.RegisterDiagnosticsServiceHandler(services, s)
}

// here restricts memory dumps and CPU profiles to local clients with full settings-folder access (server.Here),
// because dumps inspect the entire process across all profiles and write files locally.
func here(ctx context.Context) error {
	if server.Here(ctx) {
		return nil
	}
	return connect.NewError(connect.CodePermissionDenied, "Memory dumps and CPU profiles can only be made from a client on the computer "+
		"that runs icebath, connected for the whole settings folder.")
}

func (s *service) HeapDump(ctx context.Context, request *diagnosticsv1.HeapDumpRequest) (*diagnosticsv1.HeapDumpResponse, error) {
	if err := here(ctx); err != nil {
		return nil, err
	}
	return s.dumped.Once(ctx, "", request.GetRequestId(), func() (*diagnosticsv1.HeapDumpResponse, error) {
		dump, err := s.diagnostics.Dump(diagnostics.Manual)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err.Error())
		}
		return &diagnosticsv1.HeapDumpResponse{Dump: message(dump)}, nil
	})
}

func (s *service) Dumps(ctx context.Context, _ *diagnosticsv1.DumpsRequest) (*diagnosticsv1.DumpsResponse, error) {
	if err := here(ctx); err != nil {
		return nil, err
	}
	response := &diagnosticsv1.DumpsResponse{Folder: s.diagnostics.Folder()}
	for _, dump := range s.diagnostics.Dumps() {
		response.Dumps = append(response.Dumps, message(dump))
	}
	return response, nil
}

func (s *service) CpuProfile(ctx context.Context, request *diagnosticsv1.CpuProfileRequest) (*diagnosticsv1.CpuProfileResponse, error) {
	if err := here(ctx); err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.profiled.Once(ctx, "", key, func() (*diagnosticsv1.CpuProfileResponse, error) {
		// A recording with a request ID runs its whole time, so a request sent again after the caller left gets its profile.
		ctx := ctx
		if key != "" {
			ctx = context.WithoutCancel(ctx)
		}
		profiled, err := s.diagnostics.ProfileCPU(ctx, request.GetDuration().AsDuration())
		switch {
		case errors.Is(err, diagnostics.ErrProfiling):
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		case err != nil && ctx.Err() != nil:
			return nil, connect.NewError(connect.CodeCanceled, err.Error())
		case err != nil:
			return nil, connect.NewError(connect.CodeInternal, err.Error())
		}
		response := &diagnosticsv1.CpuProfileResponse{Path: profiled.Path, Text: profiled.Text, Recorded: durationpb.New(profiled.Recorded),
			Sampled: durationpb.New(profiled.Sampled), Continuous: profiled.Continuous}
		for _, busy := range profiled.Busiest {
			response.Functions = append(response.Functions, &diagnosticsv1.Function{Name: busy.Name, Place: busy.Place,
				Flat: durationpb.New(busy.Flat), Cumulative: durationpb.New(busy.Cumulative)})
		}
		return response, nil
	})
}

// message converts a saved memory dump to its protobuf form.
func message(dump diagnostics.Dump) *diagnosticsv1.Dump {
	out := &diagnosticsv1.Dump{At: timestamppb.New(dump.At), Pid: int32(dump.PID), Size: dump.Size, Profile: dump.Profile,
		Facts: dump.Facts}
	switch dump.Trigger {
	case diagnostics.Manual:
		out.Trigger = diagnosticsv1.Trigger_TRIGGER_MANUAL
	case diagnostics.High:
		out.Trigger = diagnosticsv1.Trigger_TRIGGER_HIGH
	case diagnostics.Last:
		out.Trigger = diagnosticsv1.Trigger_TRIGGER_LAST
	}
	return out
}
