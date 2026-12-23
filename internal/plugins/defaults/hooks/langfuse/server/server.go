package server

import (
	"context"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/status"
	langfusev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1/langfusev1connect"
	statusv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
)

// flushLimit bounds manual /langfuse flush operations.
const flushLimit = 30 * time.Second

type service struct {
	config *config.Config
	traces *traces.Traces
	// Answers of Test requests that carried a request ID
	tested server.Receipts[*langfusev1.TestResponse]
}

func Register(registry *server.Registry, cfg *config.Config, traced *traces.Traces) {
	registry.Register(&service{config: cfg, traces: traced})
}

func (s *service) Mount(services *connect.Server) {
	langfusev1connect.RegisterLangfuseServiceHandler(services, s)
}

// Reads opens to an agent process the procedures that only read the profile's trace export state, which carries no secret.
func (s *service) Reads() []string {
	return []string{langfusev1connect.LangfuseServiceStatusProcedure, langfusev1connect.LangfuseServiceWatchProcedure}
}

// stamp converts a time.Time to a protobuf Timestamp, returning nil for zero.
func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// marks maps status marks to their wire values, built on first use.
var marks = sync.OnceValue(func() map[status.Mark]statusv1.Mark {
	return map[status.Mark]statusv1.Mark{status.Plain: statusv1.Mark_MARK_UNSPECIFIED, status.Good: statusv1.Mark_MARK_GOOD,
		status.Off: statusv1.Mark_MARK_OFF, status.Warn: statusv1.Mark_MARK_WARN, status.Bad: statusv1.Mark_MARK_BAD}
})

// Standing converts an internal traces.Standing into its protobuf representation.
func Standing(standing traces.Standing) *langfusev1.Standing {
	headline, mark := traces.Headline(standing)
	return &langfusev1.Standing{Enabled: standing.Enabled, On: standing.On, Off: standing.Off, Address: standing.Shown, Cloud: standing.Cloud,
		PublicKey: standing.Public, SecretKeySet: standing.Secret != "", Problems: standing.Problems, Warnings: standing.Warnings,
		Capture: standing.Capture, Carried: traces.Carried(standing.Capture), SampleRate: standing.Sample, EndUser: standing.EndUser,
		Media: standing.Media, Environment: standing.Environment, Release: standing.Release, Sent: standing.Sent, Refused: standing.Refused,
		Dropped: standing.Dropped, Failures: standing.Failures, Uploads: standing.Uploads, UploadFailures: standing.UploadFails,
		Last: stamp(standing.Last), Tried: stamp(standing.Tried), Failure: standing.Failure, KeysRefused: standing.Keys,
		Waiting: int32(standing.Waiting), Retrying: int32(standing.Retrying), Spooled: int32(standing.Spooled), Open: int32(standing.Open),
		Running: standing.Running, Leaves: traces.Leaves(standing.Target), Headline: headline, Mark: marks()[mark],
		Confirm: traces.Confirm(standing.Target), Said: traces.Said(standing)}
}

func (s *service) Status(ctx context.Context, request *langfusev1.ProfileRequest) (*langfusev1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &langfusev1.StatusResponse{Standing: Standing(s.traces.Standing(cfg))}, nil
}

// Watch streams the profile's standing at once and again whenever it differs from the last one sent. It hears the traces and the
// profile's settings, and builds the standing again once the changes settled for a second.
func (s *service) Watch(ctx context.Context, request *langfusev1.ProfileRequest, out langfusev1connect.LangfuseServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	profile := cfg.Profile()
	moved := newChanges()
	defer moved.stop()
	ours := func(changed string) {
		if changed == "" || changed == profile {
			moved.heard()
		}
	}
	defer s.traces.Listen(ours)()
	defer cfg.Fresh(ours)()
	var last *langfusev1.StatusResponse
	for {
		now := &langfusev1.StatusResponse{Standing: Standing(s.traces.Standing(cfg))}
		if !proto.Equal(now, last) {
			if err := out.Send(now); err != nil {
				return err
			}
			last = now
		}
		select {
		case <-ctx.Done():
			return nil
		case <-moved.woke:
		}
	}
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

// Test sends a test trace to the profile's Langfuse project. A request whose request ID an earlier one of the profile carried gets that
// one's answer without a second trace, and a test that began finishes when its caller leaves, so that answer is what happened.
func (s *service) Test(ctx context.Context, request *langfusev1.TestRequest) (*langfusev1.TestResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.tested.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*langfusev1.TestResponse, error) {
		ok, said, took := s.traces.Tested(context.WithoutCancel(ctx), cfg)
		return &langfusev1.TestResponse{Ok: ok, Message: said, Milliseconds: took.Milliseconds()}, nil
	})
}

func (s *service) Flush(ctx context.Context, request *langfusev1.ProfileRequest) (*langfusev1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, flushLimit)
	defer cancel()
	said, _ := s.traces.Flushed(ctx, cfg.Profile())
	return &langfusev1.ChangeResponse{Message: said, Standing: Standing(s.traces.Standing(cfg))}, nil
}
