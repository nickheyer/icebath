// Package server implements the Connect RPC service for computer use driver commands.
package server

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	cuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/drivers"
	"github.com/nickheyer/icebath/v2/internal/server"
	computerusev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1/computerusev1connect"
)

type service struct {
	config  *config.Config
	driver  *cua.Driver
	catalog *drivers.Catalog
}

func Register(registry *server.Registry, cfg *config.Config, driver *cua.Driver, catalog *drivers.Catalog) {
	registry.Register(&service{config: cfg, driver: driver, catalog: catalog})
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

// toneOf returns the protobuf tone of an output line.
func toneOf(tone cua.Tone) computerusev1.Tone {
	switch tone {
	case cua.Step:
		return computerusev1.Tone_TONE_STEP
	case cua.Good:
		return computerusev1.Tone_TONE_GOOD
	case cua.Warn:
		return computerusev1.Tone_TONE_WARN
	case cua.Bad:
		return computerusev1.Tone_TONE_BAD
	case cua.Dim:
		return computerusev1.Tone_TONE_DIM
	}
	return computerusev1.Tone_TONE_UNSPECIFIED
}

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
			send(&computerusev1.Event{Kind: &computerusev1.Event_Line{Line: &computerusev1.Line{Text: text, Tone: toneOf(tone)}}})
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

// other returns the selected driver when it is not the built-in cua-driver, whose checks then do not apply, along with the error
// explaining why that driver cannot be found.
func (s *service) other(cfg *config.Config) (drivers.Driver, bool, error) {
	if drivers.Selected(cfg) == cuconfig.Cua {
		return drivers.Driver{}, false, nil
	}
	d, err := s.catalog.Active(cfg)
	return d, true, err
}

// elsewhere reports the selected extension driver and whether it can run, returning 0 when it can, 1 when it cannot, and 2 when it is
// not installed.
func elsewhere(ctx context.Context, cfg *config.Config, d drivers.Driver, err error, say cua.Say) int {
	if err != nil {
		say(err.Error(), cua.Bad)
		return 2
	}
	if d.Available(ctx, cfg) {
		say(fmt.Sprintf("The computer use driver is %s (%s), from the %s extension, and it can run. cua-driver checks do not apply to it.",
			d.Title, d.Name, d.From), cua.Good)
		return 0
	}
	say(fmt.Sprintf("The computer use driver is %s (%s), from the %s extension, and it cannot run right now. Check the extension in "+
		"/extensions, or choose another Driver in computer use settings. cua-driver checks do not apply to it.", d.Title, d.Name, d.From), cua.Bad)
	return 1
}

func (s *service) Status(ctx context.Context, request *computerusev1.StatusRequest, out computerusev1connect.ComputerUseServiceStatusServerStream) error {
	return s.stream(ctx, request.GetProfile(), out, func(cfg *config.Config, w said) (int, error) {
		if d, other, err := s.other(cfg); other {
			return elsewhere(ctx, cfg, d, err, w.say), nil
		}
		return s.driver.StatusCommand(ctx, cfg, w.say)
	})
}

func (s *service) Doctor(ctx context.Context, request *computerusev1.DoctorRequest, out computerusev1connect.ComputerUseServiceDoctorServerStream) error {
	return s.stream(ctx, request.GetProfile(), out, func(cfg *config.Config, w said) (int, error) {
		if d, other, err := s.other(cfg); other {
			if err == nil && d.Doctor != nil {
				return d.Doctor(ctx, cfg, w.say, w.out, request.GetInclude(), request.GetSkip(), request.GetJson())
			}
			return elsewhere(ctx, cfg, d, err, w.say), nil
		}
		return s.driver.Doctor(ctx, cfg, w.say, w.out, request.GetInclude(), request.GetSkip(), request.GetJson())
	})
}

func (s *service) Permissions(ctx context.Context, request *computerusev1.PermissionsRequest,
	out computerusev1connect.ComputerUseServicePermissionsServerStream) error {
	return s.stream(ctx, request.GetProfile(), out, func(cfg *config.Config, w said) (int, error) {
		d, other, err := s.other(cfg)
		switch {
		case !other:
			return s.driver.PermissionsCommand(ctx, cfg, w.say, w.out, request.GetJson())
		case !request.GetJson():
			return elsewhere(ctx, cfg, d, err, w.say), nil
		}
		ready := err == nil && d.Available(ctx, cfg)
		text, jsonErr := cua.StatusJSON(cua.Elsewhere(d.Name, d.Title, ready, err))
		if jsonErr != nil {
			return 0, jsonErr
		}
		fmt.Fprintln(w.out, text)
		if ready {
			return 0, nil
		}
		return 1, nil
	})
}

func (s *service) Grant(ctx context.Context, request *computerusev1.GrantRequest, out computerusev1connect.ComputerUseServiceGrantServerStream) error {
	return s.stream(ctx, request.GetProfile(), out, func(cfg *config.Config, w said) (int, error) {
		if d, other, err := s.other(cfg); other {
			return elsewhere(ctx, cfg, d, err, w.say), nil
		}
		return s.driver.GrantCommand(ctx, cfg, w.say, w.out, w.errOut)
	})
}

// Drivers lists the drivers the profile can select, waiting for its extensions to start so their drivers are listed.
func (s *service) Drivers(ctx context.Context, request *computerusev1.DriversRequest) (*computerusev1.DriversResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	listed := s.catalog.Settled(ctx, cfg)
	response := &computerusev1.DriversResponse{Selected: drivers.Selected(cfg)}
	if !slices.ContainsFunc(listed, func(d drivers.Driver) bool { return d.Name == response.Selected }) {
		if _, err := s.catalog.Active(cfg); err != nil {
			response.Problem = err.Error()
		}
	}
	for _, d := range listed {
		response.Drivers = append(response.Drivers, &computerusev1.DriverInfo{Name: d.Name, Title: d.Title, About: d.About,
			Available: d.Available(ctx, cfg), Builtin: d.Builtin(), Extension: d.Extension, Doctor: d.Doctor != nil})
	}
	return response, nil
}
