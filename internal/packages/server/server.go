// Package server exposes the Connect RPC service for managing programs and Python sets.
package server

import (
	"context"
	"errors"
	"strings"
	"sync"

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

// tones maps internal package tones to protobuf line tones.
var tones = sync.OnceValue(func() map[packages.Tone]packagesv1.Tone {
	return map[packages.Tone]packagesv1.Tone{
		packages.TonePlain: packagesv1.Tone_TONE_UNSPECIFIED,
		packages.ToneStep:  packagesv1.Tone_TONE_STEP,
		packages.ToneGood:  packagesv1.Tone_TONE_GOOD,
		packages.ToneWarn:  packagesv1.Tone_TONE_WARN,
		packages.ToneBad:   packagesv1.Tone_TONE_BAD,
		packages.ToneDim:   packagesv1.Tone_TONE_DIM,
	}
})

// stream forwards job lines and status updates over an RPC stream, keeping the first send error.
type stream struct {
	send     func(*packagesv1.Event) error
	terminal *packagesv1.Terminal
	err      error
	// Value the job produced, sent in the final Done event.
	result string
}

func (r *stream) Line(text string, tone packages.Tone) {
	if r.err == nil {
		r.err = r.send(&packagesv1.Event{Kind: &packagesv1.Event_Line{Line: &packagesv1.Line{Text: text, Tone: tones()[tone]}}})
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

// finish sends the final Done event, translating known errors into user-facing messages.
func (s *service) finish(r *stream, ok bool, err error) error {
	done := &packagesv1.Done{Ok: ok, Result: r.result}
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

// run executes a streaming job with the requested profile config.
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

// states maps internal program states to protobuf enum values.
var states = sync.OnceValue(func() map[packages.Standing]packagesv1.State {
	return map[packages.Standing]packagesv1.State{
		packages.Absent:      packagesv1.State_STATE_ABSENT,
		packages.Current:     packagesv1.State_STATE_CURRENT,
		packages.Outdated:    packagesv1.State_STATE_OUTDATED,
		packages.Broken:      packagesv1.State_STATE_BROKEN,
		packages.Unsupported: packagesv1.State_STATE_UNSUPPORTED,
	}
})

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
	standings := states()
	for _, p := range programs {
		out.Programs = append(out.Programs, &packagesv1.Program{Name: p.Name, Title: p.Title, About: p.About, Feature: p.Feature, State: standings[p.Standing],
			Unsupported: p.Unsupported, Python: p.Python, Version: p.Version, Pinned: p.Pinned, Build: p.Build, Optional: p.Optional, Default: p.Default,
			Removed: p.Removed, NeededBy: p.NeededBy, Used: p.Used, Shared: p.Shared, Updated: p.Updated, Provided: p.Provided})
	}
	return out, nil
}

// refusal maps package lookup or state errors to Connect status codes.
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
		return s.packages.Install(ctx, cfg, packages.InstallArgs{Names: request.GetNames(), Without: request.GetWithout(), Target: request.GetTarget(),
			Trust: request.GetTrust()}, r)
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
	out := &packagesv1.UpdatesResponse{Sets: plan.Sets, Environments: plan.Environments, Node: plan.Node, Held: plan.Held}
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
		return connect.NewError(connect.CodeInvalidArgument, "Give a program to pin.")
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

// Env returns shared environment variables for the named installed programs.
func (s *service) Env(_ context.Context, request *packagesv1.EnvRequest) (*packagesv1.EnvResponse, error) {
	return &packagesv1.EnvResponse{Env: s.packages.Env(request.GetNames())}, nil
}

// kinds maps internal run kinds to protobuf enum values.
var kinds = sync.OnceValue(func() map[packages.Kind]packagesv1.Kind {
	return map[packages.Kind]packagesv1.Kind{
		packages.KindInstall: packagesv1.Kind_KIND_INSTALL,
		packages.KindRemove:  packagesv1.Kind_KIND_REMOVE,
		packages.KindCheck:   packagesv1.Kind_KIND_CHECK,
		packages.KindUpdate:  packagesv1.Kind_KIND_UPDATE,
		packages.KindPin:     packagesv1.Kind_KIND_PIN,
		packages.KindClean:   packagesv1.Kind_KIND_CLEAN,
	}
})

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
	named := kinds()
	for _, receipt := range s.packages.History(cfg) {
		run := &packagesv1.Run{Kind: named[receipt.Kind], Started: timestamppb.New(receipt.Started), Ok: receipt.OK, Names: receipt.Names,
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

// verdicts maps internal verification verdicts to protobuf enum values.
var verdicts = sync.OnceValue(func() map[packages.Verdict]packagesv1.Verdict {
	return map[packages.Verdict]packagesv1.Verdict{
		packages.VerifiedOK:          packagesv1.Verdict_VERDICT_OK,
		packages.VerifiedAbsent:      packagesv1.Verdict_VERDICT_ABSENT,
		packages.VerifiedOutdated:    packagesv1.Verdict_VERDICT_OUTDATED,
		packages.VerifiedBroken:      packagesv1.Verdict_VERDICT_BROKEN,
		packages.VerifiedTampered:    packagesv1.Verdict_VERDICT_TAMPERED,
		packages.VerifiedUnreadable:  packagesv1.Verdict_VERDICT_UNREADABLE,
		packages.VerifiedUnsupported: packagesv1.Verdict_VERDICT_UNSUPPORTED,
		packages.VerifiedProvided:    packagesv1.Verdict_VERDICT_PROVIDED,
		packages.VerifiedStaged:      packagesv1.Verdict_VERDICT_STAGED,
	}
})

// Verify checks installed programs against the lockfile and their recorded digests, and checks or repairs the shared uv cache.
func (s *service) Verify(ctx context.Context, request *packagesv1.VerifyRequest) (*packagesv1.VerifyResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	found, err := s.packages.Verify(ctx, cfg, request.GetRepair())
	if err != nil {
		return nil, s.refusal(err)
	}
	out := &packagesv1.VerifyResponse{Cache: found.Cache, Corrupt: found.Corrupt, Repaired: found.Repaired, CacheError: found.CacheError, Ok: found.OK}
	named := verdicts()
	for _, p := range found.Programs {
		out.Programs = append(out.Programs, &packagesv1.Verified{Name: p.Name, Verdict: named[p.Verdict], Version: p.Version, Detail: p.Detail,
			Optional: p.Optional})
	}
	return out, nil
}

// Environment prepares or reuses a named isolated Python environment and returns its interpreter in the final event.
func (s *service) Environment(ctx context.Context, request *packagesv1.EnvironmentRequest, out packagesv1connect.PackageServiceEnvironmentServerStream) error {
	if strings.TrimSpace(request.GetName()) == "" {
		return connect.NewError(connect.CodeInvalidArgument, "Give the environment a name.")
	}
	if request.GetProject() == "" && len(request.GetSets()) == 0 && len(request.GetRequirements()) == 0 {
		return connect.NewError(connect.CodeInvalidArgument, "Give the Python sets, requirements, or locked project the environment installs.")
	}
	return s.run(ctx, request.GetProfile(), request.GetTerminal(), out.Send, func(cfg *config.Config, r *stream) (bool, error) {
		python, err := s.packages.Environment(ctx, cfg, packages.EnvironmentOptions{Name: request.GetName(), Sets: request.GetSets(),
			Requirements: request.GetRequirements(), Project: request.GetProject(), Extras: request.GetExtras(), Groups: request.GetGroups(), Explicit: true,
			Report: r})
		if err != nil {
			return false, err
		}
		r.result = python
		r.Line("Python environment "+request.GetName()+" is ready at "+python+".", packages.ToneGood)
		return true, nil
	})
}

// founds maps internal resolution outcomes to protobuf enum values.
var founds = sync.OnceValue(func() map[packages.Found]packagesv1.Found {
	return map[packages.Found]packagesv1.Found{
		packages.FoundMissing:  packagesv1.Found_FOUND_MISSING,
		packages.FoundExplicit: packagesv1.Found_FOUND_EXPLICIT,
		packages.FoundPath:     packagesv1.Found_FOUND_PATH,
		packages.FoundStore:    packagesv1.Found_FOUND_STORE,
		packages.FoundKnownDir: packagesv1.Found_FOUND_KNOWN_DIR,
	}
})

// Resolve reports where a command resolves for the profile and every place checked.
func (s *service) Resolve(ctx context.Context, request *packagesv1.ResolveRequest) (*packagesv1.ResolveResponse, error) {
	if strings.TrimSpace(request.GetCommand()) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Give a command to resolve.")
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	found, err := s.packages.Resolve(cfg, request.GetCommand(), request.GetProgram())
	if err != nil {
		return nil, s.refusal(err)
	}
	out := &packagesv1.ResolveResponse{Found: founds()[found.Found], Path: found.Path()}
	for _, c := range found.Candidates {
		out.Candidates = append(out.Candidates, &packagesv1.Candidate{Value: c.Value, Source: c.Source, Present: c.Present, Excluded: c.Excluded})
	}
	return out, nil
}
