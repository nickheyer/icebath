// Connect service of the package manager, through which the programs page and the pm commands reach the programs of the machine the server
// runs on
package server

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/server"
	packagesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1/packagesv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type service struct {
	packages *packages.Packages
	config   *config.Config
}

func Register(host *server.Server, cfg *config.Config, p *packages.Packages) {
	host.Register(&service{packages: p, config: cfg})
}

func (s *service) Mount(services *connect.Server) {
	packagesv1connect.RegisterPackageServiceHandler(services, s)
}

// Tones of the lines a job says, as its stream carries them
var tones = map[packages.Tone]packagesv1.Tone{
	packages.TonePlain: packagesv1.Tone_TONE_UNSPECIFIED,
	packages.ToneStep:  packagesv1.Tone_TONE_STEP,
	packages.ToneGood:  packagesv1.Tone_TONE_GOOD,
	packages.ToneWarn:  packagesv1.Tone_TONE_WARN,
	packages.ToneBad:   packagesv1.Tone_TONE_BAD,
	packages.ToneDim:   packagesv1.Tone_TONE_DIM,
}

// Reporter sending a job's lines and statuses down its stream, the first failure to send kept
type stream struct {
	send     func(*packagesv1.Event) error
	terminal *packagesv1.Terminal
	err      error
}

func (r *stream) Line(text string, tone packages.Tone) {
	if r.err == nil {
		r.err = r.send(&packagesv1.Event{Kind: &packagesv1.Event_Line{Line: &packagesv1.Line{Text: text, Tone: tones[tone]}}})
	}
}

func (r *stream) Status(text string) {
	if r.err == nil {
		r.err = r.send(&packagesv1.Event{Kind: &packagesv1.Event_Status{Status: text}})
	}
}

func (r *stream) Terminal() (bool, int) {
	return r.terminal.GetLive(), int(r.terminal.GetWidth())
}

// Ends a job's stream with how it went, a failure the person can act on said plainly
func (s *service) finish(r *stream, ok bool, err error) error {
	done := &packagesv1.Done{Ok: ok}
	if err != nil {
		message, known := s.packages.Failed(err)
		if !known {
			message = strs.Full(strings.TrimSpace(err.Error()))
		}
		done.Ok, done.Error = false, message
	}
	if r.err != nil {
		return r.err
	}
	return r.send(&packagesv1.Event{Kind: &packagesv1.Event_Done{Done: done}})
}

// Runs a job with the settings of a profile down a stream
func (s *service) run(ctx context.Context, profile string, terminal *packagesv1.Terminal, send func(*packagesv1.Event) error,
	job func(cfg *config.Config, r *stream) (bool, error)) error {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return err
	}
	r := &stream{send: send, terminal: terminal}
	ok, err := job(cfg, r)
	return s.finish(r, ok, err)
}

// States of the programs as the page reads them
var states = map[packages.Standing]packagesv1.State{
	packages.Absent:      packagesv1.State_STATE_ABSENT,
	packages.Current:     packagesv1.State_STATE_CURRENT,
	packages.Outdated:    packagesv1.State_STATE_OUTDATED,
	packages.Broken:      packagesv1.State_STATE_BROKEN,
	packages.Unsupported: packagesv1.State_STATE_UNSUPPORTED,
}

func (s *service) List(ctx context.Context, request *packagesv1.ListRequest) (*packagesv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	programs, err := s.packages.List(cfg)
	if err != nil {
		return nil, s.refusal(err)
	}
	out := &packagesv1.ListResponse{}
	for _, p := range programs {
		out.Programs = append(out.Programs, &packagesv1.Program{Name: p.Name, Title: p.Title, About: p.About, Feature: p.Feature, State: states[p.Standing],
			Unsupported: p.Unsupported, Python: p.Python, Version: p.Version, Pinned: p.Pinned, Build: p.Build, Optional: p.Optional, Default: p.Default,
			Removed: p.Removed, NeededBy: p.NeededBy, Used: p.Used, Shared: p.Shared, Updated: p.Updated})
	}
	return out, nil
}

// Failure of a read said plainly: a name no feature declares, a record that does not read, or the state folder this user cannot write
func (s *service) refusal(err error) error {
	if _, unknown := errors.AsType[*packages.UnknownError](err); unknown {
		return connect.NewError(connect.CodeNotFound, err.Error())
	}
	if message, known := s.packages.Failed(err); known {
		return connect.NewError(connect.CodeFailedPrecondition, message)
	}
	return err
}

func (s *service) Install(ctx context.Context, request *packagesv1.InstallRequest, out packagesv1connect.PackageServiceInstallServerStream) error {
	return s.run(ctx, request.GetProfile(), request.GetTerminal(), out.Send, func(cfg *config.Config, r *stream) (bool, error) {
		return s.packages.Install(ctx, cfg, packages.InstallArgs{Names: request.GetNames()}, r)
	})
}

func (s *service) Remove(ctx context.Context, request *packagesv1.RemoveRequest, out packagesv1connect.PackageServiceRemoveServerStream) error {
	return s.run(ctx, request.GetProfile(), request.GetTerminal(), out.Send, func(cfg *config.Config, r *stream) (bool, error) {
		return s.packages.Remove(ctx, cfg, request.GetNames(), r)
	})
}

func (s *service) Check(ctx context.Context, request *packagesv1.CheckRequest, out packagesv1connect.PackageServiceCheckServerStream) error {
	return s.run(ctx, request.GetProfile(), request.GetTerminal(), out.Send, func(cfg *config.Config, r *stream) (bool, error) {
		return s.packages.Check(ctx, cfg, request.GetNames(), r)
	})
}

func (s *service) Updates(ctx context.Context, request *packagesv1.UpdatesRequest) (*packagesv1.UpdatesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	plan, err := s.packages.Updates(ctx, cfg, request.GetNames())
	if err != nil {
		return nil, s.refusal(err)
	}
	out := &packagesv1.UpdatesResponse{Sets: plan.Sets, Environments: plan.Environments, Node: plan.Node}
	for _, newer := range plan.Packages {
		out.Programs = append(out.Programs, &packagesv1.Newer{Name: newer.Name, Pinned: newer.Pinned, Newest: newer.Newest, Rebuilt: newer.Rebuilt,
			Failure: newer.Failure})
	}
	return out, nil
}

func (s *service) Update(ctx context.Context, request *packagesv1.UpdateRequest, out packagesv1connect.PackageServiceUpdateServerStream) error {
	return s.run(ctx, request.GetProfile(), request.GetTerminal(), out.Send, func(cfg *config.Config, r *stream) (bool, error) {
		return s.packages.Update(ctx, cfg, request.GetNames(), r)
	})
}

func (s *service) Pin(ctx context.Context, request *packagesv1.PinRequest, out packagesv1connect.PackageServicePinServerStream) error {
	if strings.TrimSpace(request.GetName()) == "" {
		return connect.NewError(connect.CodeInvalidArgument, "Name the program to pin.")
	}
	return s.run(ctx, request.GetProfile(), request.GetTerminal(), out.Send, func(cfg *config.Config, r *stream) (bool, error) {
		return s.packages.Pin(ctx, cfg, request.GetName(), request.GetVersion(), r)
	})
}

func (s *service) Clean(ctx context.Context, request *packagesv1.CleanRequest, out packagesv1connect.PackageServiceCleanServerStream) error {
	return s.run(ctx, request.GetProfile(), request.GetTerminal(), out.Send, func(cfg *config.Config, r *stream) (bool, error) {
		return s.packages.Clean(ctx, cfg, r)
	})
}

// Variables of the installed programs, which every profile of this machine runs the one copy of, so no profile's choices change them
func (s *service) Env(_ context.Context, request *packagesv1.EnvRequest) (*packagesv1.EnvResponse, error) {
	return &packagesv1.EnvResponse{Env: s.packages.Env(request.GetNames())}, nil
}

// Kinds of the runs as the page reads them
var kinds = map[packages.Kind]packagesv1.Kind{
	packages.KindInstall: packagesv1.Kind_KIND_INSTALL,
	packages.KindRemove:  packagesv1.Kind_KIND_REMOVE,
	packages.KindCheck:   packagesv1.Kind_KIND_CHECK,
	packages.KindUpdate:  packagesv1.Kind_KIND_UPDATE,
	packages.KindPin:     packagesv1.Kind_KIND_PIN,
	packages.KindClean:   packagesv1.Kind_KIND_CLEAN,
}

func (s *service) Log(ctx context.Context, request *packagesv1.LogRequest) (*packagesv1.LogResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	text, err := s.packages.Log(cfg, request.GetPath())
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, strs.Full(err.Error()))
	}
	return &packagesv1.LogResponse{Text: text}, nil
}

func (s *service) History(ctx context.Context, request *packagesv1.HistoryRequest) (*packagesv1.HistoryResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	out := &packagesv1.HistoryResponse{}
	for _, receipt := range s.packages.History(cfg) {
		run := &packagesv1.Run{Kind: kinds[receipt.Kind], Started: timestamppb.New(receipt.Started), Ok: receipt.OK, Names: receipt.Names,
			Warnings: receipt.Warnings, Refusal: receipt.Refusal}
		if !receipt.Finished.IsZero() {
			run.Finished = timestamppb.New(receipt.Finished)
		}
		for _, step := range receipt.Steps {
			run.Steps = append(run.Steps, &packagesv1.Step{Name: step.Name, Ok: step.OK, Detail: step.Detail, Log: step.Log, At: timestamppb.New(step.At)})
		}
		out.Runs = append(out.Runs, run)
	}
	return out, nil
}
