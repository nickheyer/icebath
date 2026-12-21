package server

import (
	"context"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/nickheyer/icebath/v2/internal/server"
	langfusev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1/langfusev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// flushLimit bounds manual /langfuse flush operations.
const flushLimit = 30 * time.Second

type service struct {
	config *config.Config
	traces *traces.Traces
}

func Register(registry *server.Registry, cfg *config.Config, traced *traces.Traces) {
	registry.Register(&service{config: cfg, traces: traced})
}

func (s *service) Mount(services *connect.Server) {
	langfusev1connect.RegisterLangfuseServiceHandler(services, s)
}

// stamp converts a time.Time to a protobuf Timestamp, returning nil for zero.
func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// Standing converts an internal traces.Standing into its protobuf representation.
func Standing(standing traces.Standing) *langfusev1.Standing {
	return &langfusev1.Standing{Enabled: standing.Enabled, On: standing.On, Off: standing.Off, Address: standing.Shown, Cloud: standing.Cloud,
		PublicKey: standing.Public, SecretKeySet: standing.Secret != "", Problems: standing.Problems, Warnings: standing.Warnings,
		Capture: standing.Capture, Carried: traces.Carried(standing.Capture), SampleRate: standing.Sample, EndUser: standing.EndUser,
		Media: standing.Media, Environment: standing.Environment, Release: standing.Release, Sent: standing.Sent, Refused: standing.Refused,
		Dropped: standing.Dropped, Failures: standing.Failures, Uploads: standing.Uploads, UploadFailures: standing.UploadFails,
		Last: stamp(standing.Last), Tried: stamp(standing.Tried), Failure: standing.Failure, KeysRefused: standing.Keys,
		Waiting: int32(standing.Waiting), Retrying: int32(standing.Retrying), Spooled: int32(standing.Spooled), Open: int32(standing.Open),
		Running: standing.Running, Leaves: traces.Leaves(standing.Target)}
}

func (s *service) Status(ctx context.Context, request *langfusev1.ProfileRequest) (*langfusev1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &langfusev1.StatusResponse{Standing: Standing(s.traces.Standing(cfg))}, nil
}

func (s *service) Switch(ctx context.Context, request *langfusev1.SwitchRequest) (*langfusev1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// Turning tracing on sends every turn the agent takes to Langfuse, off this computer, as a webhook does, which HooksService.AddWebhook
	// and a ConfigService write of the same switch need CanLower for. Turning it off takes nothing away.
	if request.GetOn() {
		if err := server.Demand(ctx, server.CanLower, "Turning Langfuse tracing on"); err != nil {
			return nil, err
		}
	}
	said, err := traces.Switch(cfg, request.GetOn())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &langfusev1.ChangeResponse{Message: said, Standing: Standing(s.traces.Standing(cfg))}, nil
}

func (s *service) Test(ctx context.Context, request *langfusev1.ProfileRequest) (*langfusev1.TestResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	took, err := s.traces.Test(ctx, cfg)
	if err != nil {
		return &langfusev1.TestResponse{Message: strs.Full(err.Error()), Milliseconds: took.Milliseconds()}, nil
	}
	return &langfusev1.TestResponse{Ok: true, Milliseconds: took.Milliseconds(), Message: "Langfuse at " + traces.Of(cfg).Shown +
		" accepted a test trace in " + strs.Span(took) + ". Look for \"icebath connection test\" in your project traces."}, nil
}

func (s *service) Flush(ctx context.Context, request *langfusev1.ProfileRequest) (*langfusev1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, flushLimit)
	defer cancel()
	sent, err := s.traces.Send(ctx, cfg.Profile())
	said := "Exported " + strs.Count(sent, "observation") + " to Langfuse."
	switch {
	case err != nil && sent == 0:
		said = strs.Full(err.Error())
	case err != nil:
		said += " " + strs.Full(err.Error())
	case sent == 0:
		said = "No traces queued for export."
	}
	return &langfusev1.ChangeResponse{Message: said, Standing: Standing(s.traces.Standing(cfg))}, nil
}
