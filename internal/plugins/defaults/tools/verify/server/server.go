// Package server exposes the Connect RPC verification service.
package server

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/approvals/detect"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/recipes"
	verifytools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/tools"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	verifyv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/verify/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/verify/v1/verifyv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verbs is what VerifyService does, shared with /verify so the RPC and the slash command run the same code.
type Verbs struct {
	tools     *tools.Registry
	approvals *approvals.Approvals
	ledger    *verifytools.Ledger
	terminal  *terminal.Terminal
	// Session registry used to verify session ownership against the active profile.
	sessions *sessions.Registry
}

type service struct {
	config *config.Config
	verbs  *Verbs
}

// Register mounts VerifyService and returns its verbs, which /verify runs too.
func Register(registry *server.Registry, cfg *config.Config, toolReg *tools.Registry, ap *approvals.Approvals, ledger *verifytools.Ledger,
	host *terminal.Terminal, stores *sessions.Registry) *Verbs {
	verbs := &Verbs{tools: toolReg, approvals: ap, ledger: ledger, terminal: host, sessions: stores}
	registry.Register(&service{config: cfg, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	verifyv1connect.RegisterVerifyServiceHandler(services, s)
}

func (s *service) Run(ctx context.Context, request *verifyv1.RunRequest, out verifyv1connect.VerifyServiceRunServerStream) error {
	if !server.Local(ctx) {
		return remote()
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	// Stream live progress events, retaining the first send error.
	var sendErr error
	report, err := s.verbs.Run(ctx, cfg, request, func(text string) {
		if sendErr == nil {
			sendErr = out.Send(&verifyv1.RunEvent{Kind: &verifyv1.RunEvent_Status{Status: text}})
		}
	})
	if err != nil {
		return err
	}
	if sendErr != nil {
		return sendErr
	}
	return out.Send(&verifyv1.RunEvent{Kind: &verifyv1.RunEvent_Report{Report: report}})
}

// remote refuses a caller that is not a client on the server's computer.
func remote() error {
	return connect.NewError(connect.CodePermissionDenied, "Project verification on the server's computer can only be run from a client on that computer.")
}

// Run verifies the project in request's folder for cfg's profile: it detects or loads the recipe, runs the phases asked for, each
// command through the approvals of request's session, and returns the report. doing is told each step as it starts. Only a client on
// the server's computer runs it, for a profile that is not hosted and runs commands on this computer outside a sandbox.
func (v *Verbs) Run(ctx context.Context, cfg *config.Config, request *verifyv1.RunRequest, doing func(text string)) (*verifyv1.Report, error) {
	if !server.Local(ctx) {
		return nil, remote()
	}
	if tools.HostedProfile(cfg) {
		return nil, connect.NewError(connect.CodePermissionDenied, "Project verification on the server's computer is not available for a hosted profile.")
	}
	if v.terminal != nil {
		backend, err := v.terminal.Configured(cfg)
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, terminal.RedactError(err.Error()))
		}
		if backend.Remote || backend.Container || v.terminal.Sandboxed(cfg) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, "Project verification requires a local terminal backend.")
		}
	}
	if _, err := v.owned(ctx, cfg, request.GetSessionId()); err != nil {
		return nil, err
	}
	// Require an absolute project path since callers do not share the server working directory.
	if !filepath.IsAbs(request.GetFolder()) {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Provide an absolute path for the project directory.")
	}
	o := verifytools.Defaults()
	o.Phases, o.SkipStart, o.Save, o.DetectOnly = request.GetPhases(), request.GetSkipStart(), request.GetSave(), request.GetDetectOnly()
	o.Port = int(request.GetPort())
	if seconds := request.GetTimeout(); seconds > 0 {
		o.Timeout = time.Duration(seconds * float64(time.Second))
	}
	if seconds := request.GetReadyTimeout(); seconds > 0 {
		o.ReadyTimeout = time.Duration(seconds * float64(time.Second))
	}
	// Because the local user initiated the save explicitly, only unconditional Unwritable paths are blocked without prompting for approval.
	if v.tools != nil {
		o.Unwritable = func(path string) string { return v.tools.Unwritable(cfg, path) }
	}
	resolvedRoot := fsx.Resolved(request.GetFolder())
	o.Doing = func(text string) {
		if doing != nil {
			doing(text)
		}
	}
	// Recipe commands come from project files, so each runs through approvals.Recipe (lifecycle guard plus session approval rules and prompts).
	// When an attached UI with yolo mode runs outside a session, auto-approve normal prompts while still denying uninspectable commands.
	asked := approvals.Context{Session: request.GetSessionId(), Config: cfg, Source: "client", Viewer: true, Activity: o.Doing}
	if asked.Session == "" && server.Yolo(ctx) {
		// Approving every recipe command lowers a protection, so the window's yolo is held as /yolo is.
		if why := tools.GuardOf(ctx); why != "" {
			return nil, connect.NewError(connect.CodePermissionDenied, why)
		}
		if err := server.Demand(ctx, server.CanLower, "/yolo"); err != nil {
			return nil, err
		}
		asked.Answer = func(_, description string) string {
			if strings.Contains(description, detect.ScanIncomplete) {
				return approvals.Deny
			}
			return approvals.Once
		}
	}
	notes := map[string]string{}
	o.Allow = func(command string) error {
		if v.approvals == nil {
			return nil
		}
		verdict := v.approvals.Recipe(ctx, asked, command, resolvedRoot, true, approvals.HostScript(resolvedRoot))
		if verdict.Refusal != nil {
			return errors.New(verdict.Refusal.Message)
		}
		if verdict.Note != "" {
			notes[command] = verdict.Note
		}
		return nil
	}
	env := verifytools.Env{Config: cfg, Ledger: v.ledger, Terminal: v.terminal, Session: request.GetSessionId()}
	report, err := verifytools.Run(ctx, env, request.GetFolder(), o)
	if err != nil {
		return nil, failure(err)
	}
	told := reported(report)
	// Collect approval notes for flagged commands in execution order.
	if report.Result != nil {
		for _, phase := range report.Result.Phases {
			if note := notes[phase.Command]; note != "" {
				told.Notes = append(told.Notes, note)
				delete(notes, phase.Command)
			}
		}
		if started := report.Recipe; started != nil && report.Result.Readiness != nil && notes[started.Start] != "" {
			told.Notes = append(told.Notes, notes[started.Start])
		}
	}
	return told, nil
}

// Status reports the best known verification evidence for a working directory or session. It never runs a check.
func (s *service) Status(ctx context.Context, request *verifyv1.StatusRequest) (*verifyv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Status(ctx, cfg, request)
}

// Status reports the best known verification evidence for request's working directory, or the folder of its session, in cfg's
// profile. It never runs a check.
func (v *Verbs) Status(ctx context.Context, cfg *config.Config, request *verifyv1.StatusRequest) (*verifyv1.StatusResponse, error) {
	session, err := v.owned(ctx, cfg, request.GetSessionId())
	if err != nil {
		return nil, err
	}
	dir := request.GetCwd()
	switch {
	case dir != "" && !filepath.IsAbs(dir):
		return nil, connect.NewError(connect.CodeInvalidArgument, "Provide an absolute path for the working directory.")
	case dir == "":
		dir = session.GetDirectory()
	}
	if dir == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Provide an absolute working directory, or the ID of a session that has one.")
	}
	st, err := v.ledger.Status(ctx, cfg, session.GetSource(), request.GetSessionId(), filepath.Clean(dir))
	if err != nil {
		return nil, err
	}
	out := &verifyv1.StatusResponse{Status: st.State, Root: st.Root, SessionId: st.Session, ChangedPaths: st.Changed}
	if e := st.Event; e != nil {
		out.Evidence = &verifyv1.Evidence{Id: e.ID, CreatedAt: e.Created, SessionId: e.Session, Cwd: e.Cwd, Root: e.Root, Command: e.Command,
			CanonicalCommand: e.Canonical, Kind: e.Kind, Scope: e.Scope, Status: e.Status, ExitCode: int32(e.Code), OutputSummary: e.Summary}
	}
	return out, nil
}

// owned returns session id when it belongs to cfg's profile, nil for an empty id, and a not-found error otherwise.
func (v *Verbs) owned(ctx context.Context, cfg *config.Config, id string) (*sessionsv1.Session, error) {
	if id == "" {
		return nil, nil
	}
	store, err := v.sessions.Of(cfg)
	if err != nil {
		return nil, err
	}
	session, err := store.Get(ctx, id)
	switch {
	case err != nil && !errors.Is(err, sessions.ErrNotFound):
		return nil, err
	case err != nil || session.GetProfile() != cfg.Profile():
		return nil, connect.NewError(connect.CodeNotFound, "Session "+id+" does not exist in profile "+cfg.Profile()+". Your sessions are in /sessions.")
	}
	return session, nil
}

// failure maps domain verification errors to Connect error codes.
func failure(err error) error {
	_, notFolder := errors.AsType[*verifytools.NotFolderError](err)
	_, notStep := errors.AsType[*verifytools.NotStepError](err)
	_, noRecipe := errors.AsType[*verifytools.NoRecipeError](err)
	switch {
	case notFolder || notStep:
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	case noRecipe:
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return err
}

// reported converts a verifytools.Report into its protobuf representation.
func reported(report *verifytools.Report) *verifyv1.Report {
	r := report.Recipe
	out := &verifyv1.Report{
		Root: report.Root,
		Ok:   report.OK(),
		Recipe: &verifyv1.Recipe{Name: r.Name, Kind: r.Kind, Bootstrap: r.Bootstrap, Build: r.Build, Test: r.Test, Start: r.Start, Port: int32(r.Port),
			ReadinessPath: r.ReadinessPath, Evidence: r.Evidence, Manifest: report.Manifest, Saved: report.Saved},
	}
	if report.Result == nil {
		return out
	}
	for _, p := range report.Result.Phases {
		phase := &verifyv1.Phase{Phase: p.Phase, Command: p.Command, Ok: p.OK(), TimedOut: p.TimedOut, Seconds: p.Duration, Tail: p.Tail}
		if p.ExitCode != nil {
			code := int32(*p.ExitCode)
			phase.ExitCode = &code
		}
		out.Phases = append(out.Phases, phase)
	}
	if ready := report.Result.Readiness; ready != nil {
		out.Readiness = readiness(ready)
	}
	return out
}

func readiness(r *recipes.Readiness) *verifyv1.Readiness {
	out := &verifyv1.Readiness{Url: r.URL, Ready: r.Ready, Seconds: r.Duration, Error: r.Error, Tail: r.Tail}
	if r.Status != nil {
		status := int32(*r.Status)
		out.Status = &status
	}
	return out
}
