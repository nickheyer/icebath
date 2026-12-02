// Connect service of verify, through which the app and the command line check a project on the machine the server runs on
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
	// Session stores, which tell whether the session a run is evidence for is of the profile it runs on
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
	// A run is evidence only for a session of the profile it runs on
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
			return connect.NewError(connect.CodeNotFound, "There is no session "+id+" of "+cfg.Profile()+". Your sessions are in /sessions.")
		}
	}
	// The folder is the caller's own, which only a whole path names: the server's working folder is no caller's
	if !filepath.IsAbs(request.GetFolder()) {
		return connect.NewError(connect.CodeInvalidArgument, "Name the folder of the project by its whole path.")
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
	// What the run does now goes out as it happens, the first failure to send kept and the rest let go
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

// Error of a run as the caller reads it: a folder or a step that is none, or a folder holding no project, as a request it can fix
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

// The report of a run as the service sends it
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
