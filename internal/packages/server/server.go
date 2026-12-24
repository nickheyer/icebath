// Package server exposes the Connect RPC service for managing programs and Python sets.
package server

import (
	"context"
	"errors"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/server"
	packagesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/packages/v1/packagesv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// service is PackageService over the programs of every profile the server hosts.
type service struct {
	verbs  *Verbs
	config *config.Config
}

// Register adds PackageService to host.
func Register(host *server.Server, cfg *config.Config, p *packages.Packages) {
	host.Register(&service{verbs: NewVerbs(cfg, p), config: cfg})
}

// Mount serves PackageService on services.
func (s *service) Mount(services *connect.Server) {
	packagesv1connect.RegisterPackageServiceHandler(services, s)
}

// Guards keeps every call that downloads, runs, repairs, changes or deletes programs to the user of an icebath client. Verify needs the
// capability only when it repairs, so it demands it itself.
func (s *service) Guards() map[string]string {
	return map[string]string{
		packagesv1connect.PackageServiceInstallProcedure:     server.CanLower,
		packagesv1connect.PackageServiceRemoveProcedure:      server.CanLower,
		packagesv1connect.PackageServiceCheckProcedure:       server.CanLower,
		packagesv1connect.PackageServiceUpdateProcedure:      server.CanLower,
		packagesv1connect.PackageServicePinProcedure:         server.CanLower,
		packagesv1connect.PackageServiceCleanProcedure:       server.CanLower,
		packagesv1connect.PackageServiceEnvironmentProcedure: server.CanLower,
	}
}

// tones maps internal package tones to protobuf line tones.
var tones = sync.OnceValue(func() map[packages.Tone]packagesv1.Tone {
	return map[packages.Tone]packagesv1.Tone{
		packages.TonePlain:  packagesv1.Tone_TONE_UNSPECIFIED,
		packages.ToneStep:   packagesv1.Tone_TONE_STEP,
		packages.ToneGood:   packagesv1.Tone_TONE_GOOD,
		packages.ToneWarn:   packagesv1.Tone_TONE_WARN,
		packages.ToneBad:    packagesv1.Tone_TONE_BAD,
		packages.ToneDetail: packagesv1.Tone_TONE_DETAIL,
	}
})

// stages maps the stages of progress updates to protobuf values.
var stages = sync.OnceValue(func() map[string]packagesv1.Stage {
	return map[string]packagesv1.Stage{
		packages.StageStep:     packagesv1.Stage_STAGE_STEP,
		packages.StageDownload: packagesv1.Stage_STAGE_DOWNLOAD,
		packages.StageUnpack:   packagesv1.Stage_STAGE_UNPACK,
		packages.StageVerify:   packagesv1.Stage_STAGE_VERIFY,
	}
})

// stream forwards a job's lines, typed progress and record over an RPC stream, keeping the first send error. A job reports from the
// goroutines of its downloads too, so sends are serialized.
type stream struct {
	mu   sync.Mutex
	send func(*packagesv1.Event) error
	err  error
	// Value the job produced, sent in the final Done event.
	result string
	// Steps of the job that failed, sent again in the final Done event.
	failed []*packagesv1.Step
}

// emit sends event unless a send already failed.
func (r *stream) emit(event *packagesv1.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err == nil {
		r.err = r.send(event)
	}
}

// Line sends one log line.
func (r *stream) Line(text string, tone packages.Tone) {
	r.emit(&packagesv1.Event{Kind: &packagesv1.Event_Line{Line: &packagesv1.Line{Text: text, Tone: tones()[tone]}}})
}

// Status sends text as the progress of a labelled step.
func (r *stream) Status(text string) {
	r.Progress(packages.Advance{Stage: packages.StageStep, Text: text})
}

// Live reports true: a stream carries progress events, and the client decides how to show them.
func (r *stream) Live() bool { return true }

// Progress sends a typed progress update.
func (r *stream) Progress(update packages.Advance) {
	stage, ok := stages()[update.Stage]
	if !ok {
		stage = packagesv1.Stage_STAGE_STEP
	}
	r.emit(&packagesv1.Event{Kind: &packagesv1.Event_Progress{Progress: &packagesv1.Progress{Stage: stage, Program: update.Program,
		Done: update.Done, Total: update.Total, Text: update.Text}}})
}

// Stepped sends the outcome of one program, with the end of its failure log, and keeps a failed one for the final event.
func (r *stream) Stepped(step packages.Step) {
	sent := stepOf(step)
	sent.LogTail = packages.Tail(step.Log)
	if !step.OK {
		r.mu.Lock()
		r.failed = append(r.failed, sent)
		r.mu.Unlock()
	}
	r.emit(&packagesv1.Event{Kind: &packagesv1.Event_Step{Step: sent}})
}

// Warned sends a problem that did not fail the run.
func (r *stream) Warned(message string) {
	r.emit(&packagesv1.Event{Kind: &packagesv1.Event_Warning{Warning: message}})
}

// Refused sends why the run refused to install a program.
func (r *stream) Refused(detail string) {
	r.emit(&packagesv1.Event{Kind: &packagesv1.Event_Refusal{Refusal: detail}})
}

// stepOf converts a recorded step to its protobuf message.
func stepOf(step packages.Step) *packagesv1.Step {
	return &packagesv1.Step{Name: step.Name, Ok: step.OK, Detail: step.Detail, Log: step.Log, At: timestamppb.New(step.At)}
}

// finish sends the final Done event, translating known errors into user-facing messages.
func (s *service) finish(r *stream, ok bool, err error) error {
	done := &packagesv1.Done{Ok: ok, Result: r.result}
	if err != nil {
		message, known := s.verbs.packages.Failed(err)
		if !known {
			message = strs.Full(strings.TrimSpace(err.Error()))
		}
		done.Ok, done.Error = false, message
	}
	r.mu.Lock()
	done.Failed = r.failed
	failed := r.err
	r.mu.Unlock()
	if failed != nil {
		return failed
	}
	return r.send(&packagesv1.Event{Kind: &packagesv1.Event_Done{Done: done}})
}

// run executes a streaming job with the requested profile config.
func (s *service) run(ctx context.Context, profile string, send func(*packagesv1.Event) error,
	job func(cfg *config.Config, r *stream) (bool, error)) error {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return err
	}
	r := &stream{send: send}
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

// List returns every program of the profile with what can be done to it.
func (s *service) List(ctx context.Context, request *packagesv1.ListRequest) (*packagesv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	programs, err := s.verbs.List(cfg)
	if err != nil {
		return nil, s.refusal(err)
	}
	out := &packagesv1.ListResponse{}
	for _, p := range programs {
		out.Programs = append(out.Programs, programOf(cfg, p))
	}
	return out, nil
}

// programOf converts a program of cfg's profile to its protobuf message, with what can be done to it and the note about its state.
func programOf(cfg *config.Config, p packages.Program) *packagesv1.Program {
	program := &packagesv1.Program{Name: p.Name, Title: p.Title, About: p.About, Feature: p.Feature, State: states()[p.Standing],
		Unsupported: p.Unsupported, Python: p.Python, Version: p.Version, Pinned: p.Pinned, Build: p.Build, Optional: p.Optional,
		Default: p.Default, Removed: p.Removed, NeededBy: p.NeededBy, Used: p.Used, Shared: p.Shared, Updated: p.Updated,
		Provided: p.Provided, Section: Section(cfg, p), Kept: p.Kept, Size: p.Size, Note: Note(p)}
	for _, action := range Actions(p) {
		program.Actions = append(program.Actions, &packagesv1.Action{Verb: action.Verb, About: action.About, Confirm: action.Confirm})
	}
	return program
}

// refusal maps package lookup or state errors to Connect status codes.
func (s *service) refusal(err error) error {
	if _, unknown := errors.AsType[*packages.UnknownError](err); unknown {
		return connect.NewError(connect.CodeNotFound, err.Error())
	}
	if message, known := s.verbs.packages.Failed(err); known {
		return connect.NewError(connect.CodeFailedPrecondition, message)
	}
	return err
}

// Install installs programs for the profile.
func (s *service) Install(ctx context.Context, request *packagesv1.InstallRequest, out packagesv1connect.PackageServiceInstallServerStream) error {
	return s.run(ctx, request.GetProfile(), out.Send, func(cfg *config.Config, r *stream) (bool, error) {
		return s.verbs.packages.Install(ctx, cfg, packages.InstallArgs{Names: request.GetNames(), Without: request.GetWithout(),
			Target: request.GetTarget(), Trust: request.GetTrust()}, r)
	})
}

// Remove removes programs from the profile.
func (s *service) Remove(ctx context.Context, request *packagesv1.RemoveRequest, out packagesv1connect.PackageServiceRemoveServerStream) error {
	if len(request.GetNames()) == 0 {
		return connect.NewError(connect.CodeInvalidArgument, "Name the programs to remove.")
	}
	return s.run(ctx, request.GetProfile(), out.Send, func(cfg *config.Config, r *stream) (bool, error) {
		return s.verbs.packages.Remove(ctx, cfg, request.GetNames(), r)
	})
}

// Check checks programs and reinstalls the broken ones.
func (s *service) Check(ctx context.Context, request *packagesv1.CheckRequest, out packagesv1connect.PackageServiceCheckServerStream) error {
	return s.run(ctx, request.GetProfile(), out.Send, func(cfg *config.Config, r *stream) (bool, error) {
		return s.verbs.packages.Check(ctx, cfg, request.GetNames(), r)
	})
}

// Updates asks upstream which programs have newer versions.
func (s *service) Updates(ctx context.Context, request *packagesv1.UpdatesRequest) (*packagesv1.UpdatesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	plan, err := s.verbs.packages.Updates(ctx, cfg, request.GetNames())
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

// Update updates programs for every profile on this computer.
func (s *service) Update(ctx context.Context, request *packagesv1.UpdateRequest, out packagesv1connect.PackageServiceUpdateServerStream) error {
	if err := Wide(ctx); err != nil {
		return err
	}
	return s.run(ctx, request.GetProfile(), out.Send, func(cfg *config.Config, r *stream) (bool, error) {
		return s.verbs.packages.Update(ctx, cfg, request.GetNames(), r)
	})
}

// Pin pins a program to a version, or resets its pin, for every profile on this computer.
func (s *service) Pin(ctx context.Context, request *packagesv1.PinRequest, out packagesv1connect.PackageServicePinServerStream) error {
	if strings.TrimSpace(request.GetName()) == "" {
		return connect.NewError(connect.CodeInvalidArgument, "Give a program to pin.")
	}
	if err := Wide(ctx); err != nil {
		return err
	}
	return s.run(ctx, request.GetProfile(), out.Send, func(cfg *config.Config, r *stream) (bool, error) {
		return s.verbs.packages.Pin(ctx, cfg, request.GetName(), request.GetVersion(), r)
	})
}

// Clean deletes unused downloads and stale Python environments every profile on this computer shares.
func (s *service) Clean(ctx context.Context, request *packagesv1.CleanRequest, out packagesv1connect.PackageServiceCleanServerStream) error {
	if err := Wide(ctx); err != nil {
		return err
	}
	return s.run(ctx, request.GetProfile(), out.Send, func(cfg *config.Config, r *stream) (bool, error) {
		return s.verbs.packages.Clean(ctx, cfg, r)
	})
}

// Env returns shared environment variables for the named installed programs.
func (s *service) Env(_ context.Context, request *packagesv1.EnvRequest) (*packagesv1.EnvResponse, error) {
	return &packagesv1.EnvResponse{Env: s.verbs.packages.Env(request.GetNames())}, nil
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

// Log returns the whole log of a failed step.
func (s *service) Log(ctx context.Context, request *packagesv1.LogRequest) (*packagesv1.LogResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	text, err := s.verbs.packages.Log(cfg, request.GetPath())
	if err != nil {
		return nil, connect.NewError(connect.CodeNotFound, strs.Full(err.Error()))
	}
	return &packagesv1.LogResponse{Text: text}, nil
}

// History lists the profile's past runs, newest first.
func (s *service) History(ctx context.Context, request *packagesv1.HistoryRequest) (*packagesv1.HistoryResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	out := &packagesv1.HistoryResponse{}
	named := kinds()
	for _, receipt := range s.verbs.packages.History(cfg) {
		run := &packagesv1.Run{Kind: named[receipt.Kind], Started: timestamppb.New(receipt.Started), Ok: receipt.OK, Names: receipt.Names,
			Warnings: receipt.Warnings, Refusal: receipt.Refusal, Running: receipt.Running}
		if !receipt.Finished.IsZero() {
			run.Finished = timestamppb.New(receipt.Finished)
		}
		for _, step := range receipt.Steps {
			run.Steps = append(run.Steps, stepOf(step))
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

// Verify checks installed programs against the lockfile and their recorded digests, and checks or repairs the shared uv cache. A
// repair deletes files every profile shares, so it is held to CanLower and refused to a connection held to one profile.
func (s *service) Verify(ctx context.Context, request *packagesv1.VerifyRequest) (*packagesv1.VerifyResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if request.GetRepair() {
		if err := Wide(ctx); err != nil {
			return nil, err
		}
		if err := server.Demand(ctx, server.CanLower, "Repairing the shared uv cache"); err != nil {
			return nil, err
		}
	}
	found, err := s.verbs.packages.Verify(ctx, cfg, request.GetRepair())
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
	options := packages.EnvironmentOptions{Name: request.GetName(), Sets: request.GetSets(), Requirements: request.GetRequirements(),
		Project: request.GetProject(), Extras: request.GetExtras(), Groups: request.GetGroups(), Explicit: true}
	if err := Environmental(options); err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return s.run(ctx, request.GetProfile(), out.Send, func(cfg *config.Config, r *stream) (bool, error) {
		options.Report = r
		python, err := s.verbs.packages.Environment(ctx, cfg, options)
		if err != nil {
			return false, err
		}
		r.result = python
		r.Line("Python environment "+options.Name+" is ready at "+python+".", packages.ToneGood)
		return true, nil
	})
}

// Environmental refuses environment options that name no environment, or nothing for it to install.
func Environmental(options packages.EnvironmentOptions) error {
	if strings.TrimSpace(options.Name) == "" {
		return errors.New("Give the environment a name.")
	}
	if options.Project == "" && len(options.Sets) == 0 && len(options.Requirements) == 0 {
		return errors.New("Give the Python sets, requirements, or locked project the environment installs.")
	}
	return nil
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
	found, err := s.verbs.packages.Resolve(cfg, request.GetCommand(), request.GetProgram())
	if err != nil {
		return nil, s.refusal(err)
	}
	out := &packagesv1.ResolveResponse{Found: founds()[found.Found], Path: found.Path()}
	for _, c := range found.Candidates {
		out.Candidates = append(out.Candidates, &packagesv1.Candidate{Value: c.Value, Source: c.Source, Present: c.Present, Excluded: c.Excluded})
	}
	return out, nil
}
