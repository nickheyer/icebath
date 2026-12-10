// Package server implements the Connect RPC service for computer use driver commands.
package server

import (
	"context"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/nickheyer/icebath/v2/internal/server"
	computerusev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1/computerusev1connect"
)

type service struct {
	config *config.Config
	driver *cua.Driver
}

func Register(registry *server.Registry, cfg *config.Config, driver *cua.Driver) {
	registry.Register(&service{config: cfg, driver: driver})
}

func (s *service) Mount(services *connect.Server) {
	computerusev1connect.RegisterComputerUseServiceHandler(services, s)
}

// events adapts an io.Writer to emit streamed text events.
type events func(text string)

func (e events) Write(p []byte) (int, error) {
	e(string(p))
	return len(p), nil
}

// Maps internal line tones to protobuf Tone enum values.
var tones = map[cua.Tone]computerusev1.Tone{cua.Plain: computerusev1.Tone_TONE_UNSPECIFIED, cua.Step: computerusev1.Tone_TONE_STEP,
	cua.Good: computerusev1.Tone_TONE_GOOD, cua.Warn: computerusev1.Tone_TONE_WARN, cua.Bad: computerusev1.Tone_TONE_BAD, cua.Dim: computerusev1.Tone_TONE_DIM}

// said bundles output callbacks for a streamed driver command.
type said struct {
	say         cua.Say
	out, errOut events
}

// stream resolves the profile config and streams command lines, stdout/stderr, and exit code.
func (s *service) stream(ctx context.Context, name string, out interface {
	Send(*computerusev1.Event) error
}, run func(cfg *config.Config, w said) (int, error)) error {
	cfg, err := server.Profile(ctx, s.config, name)
	if err != nil {
		return err
	}
	// Serialize stream writes and stop sending after the first write error.
	var mu sync.Mutex
	var sendErr error
	send := func(event *computerusev1.Event) {
		mu.Lock()
		defer mu.Unlock()
		if sendErr == nil {
			sendErr = out.Send(event)
		}
	}
	w := said{
		say: func(text string, tone cua.Tone) {
			send(&computerusev1.Event{Kind: &computerusev1.Event_Line{Line: &computerusev1.Line{Text: text, Tone: tones[tone]}}})
		},
		out:    func(text string) { send(&computerusev1.Event{Kind: &computerusev1.Event_Out{Out: text}}) },
		errOut: func(text string) { send(&computerusev1.Event{Kind: &computerusev1.Event_Err{Err: text}}) },
	}
	code, err := run(cfg, w)
	if err != nil {
		return err
	}
	send(&computerusev1.Event{Kind: &computerusev1.Event_ExitCode{ExitCode: int32(code)}})
	return sendErr
}

func (s *service) Status(ctx context.Context, request *computerusev1.StatusRequest, out computerusev1connect.ComputerUseServiceStatusServerStream) error {
	return s.stream(ctx, request.GetProfile(), out, func(cfg *config.Config, w said) (int, error) {
		return s.driver.StatusCommand(ctx, cfg, w.say)
	})
}

func (s *service) Doctor(ctx context.Context, request *computerusev1.DoctorRequest, out computerusev1connect.ComputerUseServiceDoctorServerStream) error {
	return s.stream(ctx, request.GetProfile(), out, func(cfg *config.Config, w said) (int, error) {
		return s.driver.Doctor(ctx, cfg, w.say, w.out, request.GetInclude(), request.GetSkip(), request.GetJson())
	})
}

func (s *service) Permissions(ctx context.Context, request *computerusev1.PermissionsRequest,
	out computerusev1connect.ComputerUseServicePermissionsServerStream) error {
	return s.stream(ctx, request.GetProfile(), out, func(cfg *config.Config, w said) (int, error) {
		return s.driver.PermissionsCommand(ctx, cfg, w.say, w.out, request.GetJson())
	})
}

func (s *service) Grant(ctx context.Context, request *computerusev1.GrantRequest, out computerusev1connect.ComputerUseServiceGrantServerStream) error {
	return s.stream(ctx, request.GetProfile(), out, func(cfg *config.Config, w said) (int, error) {
		return s.driver.GrantCommand(ctx, cfg, w.say, w.out, w.errOut)
	})
}
