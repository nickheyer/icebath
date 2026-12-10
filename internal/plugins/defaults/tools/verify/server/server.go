// Package server exposes the Connect RPC verification service.
package server

import (
	"context"
	"errors"
	"path/filepath"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/recipes"
	verifytools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/tools"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	verifyv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/verify/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/verify/v1/verifyv1connect"
)

type service struct {
	config   *config.Config
	ledger   *verifytools.Ledger
	terminal *terminal.Terminal
	// Session registry used to verify session ownership against the active profile.
	sessions *sessions.Registry
}

func Register(registry *server.Registry, cfg *config.Config, ledger *verifytools.Ledger, host *terminal.Terminal, stores *sessions.Registry) {
	registry.Register(&service{config: cfg, ledger: ledger, terminal: host, sessions: stores})
}

func (s *service) Mount(services *connect.Server) {
	verifyv1connect.RegisterVerifyServiceHandler(services, s)
}

func (s *service) Run(ctx context.Context, request *verifyv1.RunRequest, out verifyv1connect.VerifyServiceRunServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	// Validate that any provided session ID belongs to the active profile.
	if id := request.GetSessionId(); id != "" {
		store, err := s.sessions.Of(cfg)
		if err != nil {
			return err
		}
		session, err := store.Get(ctx, id)
		switch {
		case err != nil && !errors.Is(err, sessions.ErrNotFound):
			return err
		case err != nil || session.GetProfile() != cfg.Profile():
			return connect.NewError(connect.CodeNotFound, "Session "+id+" does not exist in profile "+cfg.Profile()+". Your sessions are in /sessions.")
		}
	}
	// Require an absolute project path since callers do not share the server working directory.
	if !filepath.IsAbs(request.GetFolder()) {
		return connect.NewError(connect.CodeInvalidArgument, "Provide an absolute path for the project directory.")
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
	// Stream live progress events, retaining the first send error.
	var sendErr error
	o.Doing = func(text string) {
		if sendErr == nil {
			sendErr = out.Send(&verifyv1.RunEvent{Kind: &verifyv1.RunEvent_Status{Status: text}})
		}
	}
	env := verifytools.Env{Config: cfg, Ledger: s.ledger, Terminal: s.terminal, Session: request.GetSessionId()}
	report, err := verifytools.Run(ctx, env, request.GetFolder(), o)
	if err != nil {
		return failure(err)
	}
	if sendErr != nil {
		return sendErr
	}
	return out.Send(&verifyv1.RunEvent{Kind: &verifyv1.RunEvent_Report{Report: reported(report)}})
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
