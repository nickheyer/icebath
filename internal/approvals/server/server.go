package server

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	approvalsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/approvals/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/approvals/v1/approvalsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type service struct {
	approvals *approvals.Approvals
	config    *config.Config
	sessions  *sessions.Sessions
	terminal  *terminal.Terminal
	tools     *tools.Registry
}

func Register(host *server.Server, a *approvals.Approvals, cfg *config.Config, s *sessions.Sessions, tm *terminal.Terminal, toolset *tools.Registry) {
	a.Risky(toolset.Risks)
	service := &service{approvals: a, config: cfg, sessions: s, terminal: tm, tools: toolset}
	a.OnYolo(service.keepYolo)
	host.Register(service)
}

// Keeps whether a session skips asking on its record, whichever way it changed, so the session skips again once it is opened again
func (s *service) keepYolo(id string) {
	store, err := s.sessions.Current()
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("The session store could not be opened to keep whether a session skips approvals")
		return
	}
	on := s.approvals.Yolo(id)
	if err := store.Update(context.Background(), id, sessions.Change{Yolo: &on}); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Whether the session skips approvals could not be kept on its record")
	}
}

func (s *service) Mount(services *connect.Server) {
	approvalsv1connect.RegisterApprovalsServiceHandler(services, s)
}

func (s *service) Test(ctx context.Context, request *approvalsv1.TestRequest) (*approvalsv1.TestResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	backend, found := s.terminal.Named(cfg, request.GetBackend())
	if request.GetBackend() == "" {
		if backend, err = s.terminal.Configured(cfg); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
	} else if !found {
		return nil, connect.NewError(connect.CodeInvalidArgument, "icebath has no place to run commands named “"+request.GetBackend()+"”. Name one such as local or docker.")
	}
	e := s.approvals.Evaluate(cfg, "", request.GetCommand(), backend.Name, backend.Isolated)
	return &approvalsv1.TestResponse{Command: e.Command, Backend: e.Backend, Verdict: e.Verdict, ExitCode: int32(e.Code), Rule: e.Rule,
		Detail: e.Detail, Variants: e.Variants}, nil
}

func (s *service) Suggest(ctx context.Context, request *approvalsv1.SuggestRequest) (*approvalsv1.SuggestResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := cmp.Or(request.GetStore(), cfg.GetString(sessionsconfig.Store))
	store, err := s.sessions.Store(name)
	if err != nil {
		// A store the settings name by a variable is said as they write it, never as the name the variable reads as
		if written := cast.ToString(cfg.Written(sessionsconfig.Store)); request.GetStore() == "" && written != name {
			return nil, connect.NewError(connect.CodeNotFound, "There is no session storage that "+strings.TrimSpace(written)+" reads as. "+
				"Storage, an option of Session storage, picks one.")
		}
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	days := 90
	if request.Days != nil {
		days = int(request.GetDays())
	}
	proposals, err := s.approvals.Suggest(ctx, cfg, store, name, days, cmp.Or(int(request.GetMinCount()), 2), cmp.Or(int(request.GetLimit()), 20))
	if err != nil {
		return nil, err
	}
	response := &approvalsv1.SuggestResponse{Days: int32(days), Allowed: int32(s.approvals.Count(cfg))}
	for _, p := range proposals {
		response.Proposals = append(response.Proposals, &approvalsv1.Proposal{Pattern: p.Pattern, Kind: p.Kind, Count: int32(p.Count), Classes: p.Classes,
			Examples: p.Examples})
	}
	return response, nil
}

func (s *service) List(ctx context.Context, request *approvalsv1.ListRequest) (*approvalsv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &approvalsv1.ListResponse{Winning: s.approvals.Winning(cfg), Launched: s.approvals.Launched()}
	kinds := s.approvals.Kinds()
	for _, entry := range s.approvals.Listed(cfg, kinds) {
		response.Allowed = append(response.Allowed, entry.Value)
		response.Entries = append(response.Entries, &approvalsv1.Entry{Value: entry.Value, Kind: entry.Kind, Title: entry.Title, Through: entry.Through,
			About: entry.About})
	}
	for _, kind := range kinds {
		response.Kinds = append(response.Kinds, &approvalsv1.Kind{Value: kind.Value, About: kind.About})
	}
	if id := request.GetSession(); id != "" && s.owned(ctx, request.GetProfile(), id) == nil {
		response.Skipped = s.approvals.Skips(id)
	}
	return response, nil
}

// Refuses a session that is not of the profile the request names, its window's for a request that names none, else the one in use, so a
// window on a shared server never reads or changes whether a session of another profile asks
func (s *service) owned(ctx context.Context, named, id string) error {
	cfg, err := server.Profile(ctx, s.config, named)
	if err != nil {
		return err
	}
	of, err := s.sessions.Profile(ctx, cfg, id)
	if err != nil || of.Profile() != cfg.Profile() {
		return connect.NewError(connect.CodeNotFound, "There is no session "+id+" in the profile "+cfg.Profile()+".")
	}
	return nil
}

func (s *service) Allow(ctx context.Context, request *approvalsv1.AllowRequest) (*approvalsv1.AllowResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	added, size, err := s.approvals.Allow(cfg, request.GetPatterns())
	if err != nil {
		return nil, err
	}
	return &approvalsv1.AllowResponse{Added: added, Size: int32(size)}, nil
}

func (s *service) Disallow(ctx context.Context, request *approvalsv1.DisallowRequest) (*approvalsv1.DisallowResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	removed, err := s.approvals.Disallow(cfg, request.GetPatterns())
	if err != nil {
		return nil, err
	}
	if !removed {
		does := "does"
		if len(request.GetPatterns()) > 1 {
			does = "do"
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("%s %s not run without asking, so there is nothing to remove.",
			strs.And(request.GetPatterns()), does))
	}
	return &approvalsv1.DisallowResponse{}, nil
}

func (s *service) Change(ctx context.Context, request *approvalsv1.ChangeRequest) (*approvalsv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.approvals.Change(cfg, request.GetOld(), request.GetNew()); err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &approvalsv1.ChangeResponse{}, nil
}

func (s *service) Mode(ctx context.Context, request *approvalsv1.ModeRequest) (*approvalsv1.ModeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	note, err := s.approvals.SetMode(cfg, request.GetMode())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return &approvalsv1.ModeResponse{Note: note}, nil
}

func (s *service) Skip(ctx context.Context, request *approvalsv1.SkipRequest) (*approvalsv1.SkipResponse, error) {
	if id := request.GetSession(); id != "" {
		if err := s.owned(ctx, request.GetProfile(), id); err != nil {
			return nil, err
		}
	}
	note, err := s.approvals.Skip(request.GetSession(), request.GetOn())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &approvalsv1.SkipResponse{Note: note}, nil
}
