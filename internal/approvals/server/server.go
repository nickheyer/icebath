package server

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	approvalsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/approvals/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/approvals/v1/approvalsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type service struct {
	approvals *approvals.Approvals
	config    *config.Config
	sessions  *sessions.Sessions
	terminal  *terminal.Terminal
	tools     *tools.Registry
	// Answers of the allowlist changes that carried a request ID, for the same request sent again
	allowed    server.Receipts[*approvalsv1.AllowResponse]
	disallowed server.Receipts[*approvalsv1.DisallowResponse]
	replaced   server.Receipts[*approvalsv1.ChangeResponse]
}

// requested is the scope a request ID is kept under: the profile the request acts for and everything the request says, so the same ID
// sent with another request is another request.
func requested(profile string, request proto.Message) string {
	// A request a handler was given decoded from the wire marshals again without fail.
	data, _ := proto.MarshalOptions{Deterministic: true}.Marshal(request)
	sum := sha256.Sum256(data)
	return profile + "\x00" + hex.EncodeToString(sum[:])
}

// Register mounts the approvals service and hands the words of /approvals it answers to the approvals host.
func Register(host *server.Server, a *approvals.Approvals, cfg *config.Config, s *sessions.Sessions, tm *terminal.Terminal, toolset *tools.Registry) {
	a.Risky(toolset.Risks)
	service := &service{approvals: a, config: cfg, sessions: s, terminal: tm, tools: toolset}
	a.OnMode(service.keepMode)
	// The agent's /approvals routes its allowlist, suggestion and check words to the service's verbs.
	a.Answering(&Verbs{s: service})
	host.Register(service)
}

// keepMode writes a session's approval mode to its record whenever it changes, so the session asks the same way after it is released
// and loaded again.
func (s *service) keepMode(id string) {
	var store sessions.Store
	var err error
	if prof, pErr := s.sessions.Profile(context.Background(), s.config, id); pErr == nil {
		store, err = s.sessions.Of(prof)
	} else {
		store, err = s.sessions.Current()
	}
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to open the session store to save the session's approval mode")
		return
	}
	mode := s.approvals.SessionMode(id)
	switch err := store.Update(context.Background(), id, sessions.Change{ApprovalMode: &mode}); {
	case errors.Is(err, sessions.ErrNotFound):
		// A mode set before the session has a record is written when the session is loaded (Approvals.Restore).
	case err != nil:
		log.Warn().Str("session", id).Err(err).Msg("Failed to save the session's approval mode")
	}
}

func (s *service) Mount(services *connect.Server) {
	approvalsv1connect.RegisterApprovalsServiceHandler(services, s)
}

// Guards keeps what loosens the approval rules to the user: allowing a command for good, changing or turning down the mode, and
// skipping approvals. An agent process never calls them, and a program nothing shows to be the user's waits for the user's word.
func (s *service) Guards() map[string]string {
	return map[string]string{
		approvalsv1connect.ApprovalsServiceAllowProcedure:  server.CanLower,
		approvalsv1connect.ApprovalsServiceChangeProcedure: server.CanLower,
		approvalsv1connect.ApprovalsServiceModeProcedure:   server.CanLower,
		approvalsv1connect.ApprovalsServiceSkipProcedure:   server.CanLower,
	}
}

func (s *service) Test(ctx context.Context, request *approvalsv1.TestRequest) (*approvalsv1.TestResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if id := request.GetSession(); id != "" {
		if err := s.owned(ctx, request.GetProfile(), id); err != nil {
			return nil, err
		}
	}
	return s.test(cfg, request.GetSession(), request.GetCommand(), request.GetBackend())
}

// test evaluates command for session id of cfg ("" for the profile's mode) on the backend named backend, or on the configured one when
// backend is empty.
func (s *service) test(cfg *config.Config, id, command, backend string) (*approvalsv1.TestResponse, error) {
	if strings.TrimSpace(command) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Give the command to test.")
	}
	chosen, found := s.terminal.Named(cfg, backend)
	if backend == "" {
		var err error
		if chosen, err = s.terminal.Configured(cfg); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
	} else if !found {
		var names []string
		for _, known := range s.terminal.Of(cfg) {
			names = append(names, known.Name)
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("There is no command backend named %s. Name %s.",
			strs.Typed(backend), strs.Or(names)))
	}
	e := s.approvals.Evaluate(cfg, id, command, chosen.Name, chosen.Isolated)
	return &approvalsv1.TestResponse{Command: e.Command, Backend: e.Backend, Verdict: e.Verdict, Rule: e.Rule, Detail: e.Detail,
		Variants: e.Variants, BackendTitle: cmp.Or(chosen.Title, chosen.Name), Isolated: chosen.Isolated}, nil
}

func (s *service) Suggest(ctx context.Context, request *approvalsv1.SuggestRequest) (*approvalsv1.SuggestResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	days := approvals.SuggestDays
	if request.Days != nil {
		days = int(request.GetDays())
	}
	return s.suggest(ctx, cfg, request.GetStore(), days, int(request.GetMinCount()), int(request.GetLimit()))
}

// suggest proposes allowlist entries for cfg from the session store named store (the profile's own when empty), reading days of
// history (0 for all of it). least and limit default to SuggestLeast and SuggestLimit when 0.
func (s *service) suggest(ctx context.Context, cfg *config.Config, store string, days, least, limit int) (*approvalsv1.SuggestResponse,
	error) {
	if days < 0 || least < 0 || limit < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Days, the least number of approvals and the limit cannot be negative.")
	}
	least, limit = cmp.Or(least, approvals.SuggestLeast), cmp.Or(limit, approvals.SuggestLimit)
	name := cmp.Or(store, cfg.GetString(sessionsconfig.Store))
	held, err := s.sessions.Store(name)
	if err != nil {
		// Report the raw configured expression rather than its expanded env value.
		if written := cast.ToString(cfg.Written(sessionsconfig.Store)); store == "" && written != name {
			return nil, connect.NewError(connect.CodeNotFound, "Unknown session store "+strings.TrimSpace(written)+". "+
				"Select one under Storage in Session storage.")
		}
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	proposals, err := s.approvals.Suggest(ctx, cfg, held, s.tools.Tools(), days, least, limit)
	if err != nil {
		return nil, err
	}
	response := &approvalsv1.SuggestResponse{Days: int32(days), Allowed: int32(s.approvals.Count(cfg)), MinCount: int32(least),
		Limit: int32(limit)}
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
	id := request.GetSession()
	if id != "" && s.owned(ctx, request.GetProfile(), id) != nil {
		id = ""
	}
	return s.list(cfg, id), nil
}

// list answers List for cfg and for session id, which belongs to cfg's profile, or "" for the profile alone.
func (s *service) list(cfg *config.Config, id string) *approvalsv1.ListResponse {
	response := &approvalsv1.ListResponse{Winning: s.approvals.Winning(cfg), Launched: s.approvals.Launching(cfg),
		PinnedMode: approvals.Pinned(cfg), EffectiveMode: s.approvals.EffectiveMode(cfg, id)}
	kinds := s.approvals.Kinds()
	for _, entry := range s.approvals.Listed(cfg, kinds) {
		response.Allowed = append(response.Allowed, entry.Value)
		response.Entries = append(response.Entries, &approvalsv1.Entry{Value: entry.Value, Kind: entry.Kind, Title: entry.Title,
			Through: entry.Through, About: entry.About, Referencing: entry.Referencing, Unset: entry.Unset})
	}
	allowed := approvals.Allows(cfg)
	for _, kind := range kinds {
		response.Kinds = append(response.Kinds, &approvalsv1.Kind{Value: kind.Value, About: kind.About, Title: kind.Title,
			Allowed: allowed[kind.Value]})
	}
	for _, choice := range s.approvals.SessionChoices(cfg) {
		response.SessionChoices = append(response.SessionChoices, &approvalsv1.ModeChoice{Value: choice.Value, Title: choice.Title,
			About: choice.About})
	}
	if id != "" {
		response.Skipped = s.approvals.Skipping(cfg, id)
		response.SessionMode = s.approvals.Own(cfg, id)
	}
	return response
}

// owned verifies that session id belongs to the target profile so requests cannot inspect or modify another profile's sessions.
func (s *service) owned(ctx context.Context, named, id string) error {
	cfg, err := server.Profile(ctx, s.config, named)
	if err != nil {
		return err
	}
	of, err := s.sessions.Profile(ctx, cfg, id)
	if err != nil || of.Profile() != cfg.Profile() {
		return connect.NewError(connect.CodeNotFound, "Session "+id+" was not found in profile "+cfg.Profile()+".")
	}
	return nil
}

func (s *service) Allow(ctx context.Context, request *approvalsv1.AllowRequest) (*approvalsv1.AllowResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.allowed.Once(ctx, requested(cfg.Profile(), request), request.GetRequestId(), func() (*approvalsv1.AllowResponse, error) {
		added, size, err := s.approvals.Allow(cfg, request.GetPatterns())
		if err != nil {
			return nil, err
		}
		return &approvalsv1.AllowResponse{Added: added, Size: int32(size)}, nil
	})
}

func (s *service) Disallow(ctx context.Context, request *approvalsv1.DisallowRequest) (*approvalsv1.DisallowResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.disallowed.Once(ctx, requested(cfg.Profile(), request), request.GetRequestId(), func() (*approvalsv1.DisallowResponse, error) {
		if err := s.disallow(cfg, request.GetPatterns()); err != nil {
			return nil, err
		}
		return &approvalsv1.DisallowResponse{}, nil
	})
}

// disallow removes patterns from the allowlist of cfg, refusing when none of them is on it.
func (s *service) disallow(cfg *config.Config, patterns []string) error {
	removed, err := s.approvals.Disallow(cfg, patterns)
	if err != nil {
		return err
	}
	if !removed {
		verb := "is"
		if len(patterns) > 1 {
			verb = "are"
		}
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("%s %s not in the allowlist.", strs.And(patterns), verb))
	}
	return nil
}

func (s *service) Change(ctx context.Context, request *approvalsv1.ChangeRequest) (*approvalsv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.replaced.Once(ctx, requested(cfg.Profile(), request), request.GetRequestId(), func() (*approvalsv1.ChangeResponse, error) {
		if err := s.approvals.Change(cfg, request.GetOld(), request.GetNew()); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return &approvalsv1.ChangeResponse{}, nil
	})
}

func (s *service) Mode(ctx context.Context, request *approvalsv1.ModeRequest) (*approvalsv1.ModeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// The word default takes the profile back to the default mode.
	set := func() (string, error) { return s.approvals.SetMode(cfg, request.GetMode()) }
	if strings.EqualFold(strings.TrimSpace(request.GetMode()), approvals.DefaultWord) {
		set = func() (string, error) { return s.approvals.ResetMode(cfg) }
	}
	note, err := set()
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return &approvalsv1.ModeResponse{Note: note}, nil
}

func (s *service) Skip(ctx context.Context, request *approvalsv1.SkipRequest) (*approvalsv1.SkipResponse, error) {
	id := request.GetSession()
	if id != "" {
		if err := s.owned(ctx, request.GetProfile(), id); err != nil {
			return nil, err
		}
		if err := s.sessions.Guard(ctx, id); err != nil {
			return nil, err
		}
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if mode := strings.TrimSpace(request.GetMode()); mode != "" {
		note, err := s.approvals.SetSessionMode(cfg, id, mode)
		if err != nil {
			// An invalid mode name is the caller's mistake. Launch, managed pin and missing-session refusals are precondition failures.
			code := connect.CodeFailedPrecondition
			switch {
			case errors.Is(err, approvals.ErrModes):
				code = connect.CodeInvalidArgument
			case errors.Is(err, approvals.ErrLaunched):
				code = connect.CodeFailedPrecondition
			}
			return nil, connect.NewError(code, err.Error())
		}
		return &approvalsv1.SkipResponse{Note: note}, nil
	}
	note, err := s.approvals.Skip(cfg, id, request.GetOn())
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &approvalsv1.SkipResponse{Note: note}, nil
}
