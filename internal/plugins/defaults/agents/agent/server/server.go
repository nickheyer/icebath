package server

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

type service struct {
	agent *Agent
}

func Register(
	registry *server.Registry,
	cfg *config.Config,
	providers *provider.Registry,
	transports *transport.Registry,
	creds *credentials.Registry,
	catalog *models.Registry,
	toolset *tools.Registry,
	stores *sessions.Registry,
	commands *slash.Registry,
	helpers *auxiliary.Registry,
	prompts *prompt.Registry,
	checks *approvals.Registry,
	searches *web.Registry,
	skillset *skills.Registry,
	engines *contexts.Registry,
	shells *terminal.Registry,
	trees *worktrees.Registry,
	backends *delegation.Registry,
	desktops *botdesktop.Registry,
	points *hooks.Registry,
	places *projects.Registry,
	kept *trajectories.Registry,
) *Agent {
	ctx, cancel := context.WithCancel(context.Background())
	agent := &Agent{
		ctx:          ctx,
		cancel:       cancel,
		config:       cfg,
		providers:    providers,
		transports:   transports,
		credentials:  creds,
		models:       catalog,
		tools:        toolset,
		sessions:     stores,
		slash:        commands,
		auxiliary:    helpers,
		prompts:      prompts,
		approvals:    checks.Host(),
		web:          searches,
		skills:       skillset,
		contexts:     engines.Host(),
		slots:        make(chan struct{}, compressionSlots),
		terminal:     shells.Host(),
		learned:      auxiliary.NewState(),
		life:         newAgentLife(),
		runs:         map[string]*run{},
		worktrees:    trees.Host(),
		projects:     places.Host(),
		delegation:   backends,
		tree:         newSpawnTree(),
		hooks:        points.Host(),
		trajectories: kept.Host(),
		ended:        map[string]bool{},
		commands:     map[string]*observing{},
		left:         map[string][]queued{},
	}
	agent.async = newDelegations(agent)
	agent.guard(cfg)
	agent.approvals.OnYolo(agent.skipped)
	stores.OnStart(agent.serve)
	stores.OnRelease(func(_ context.Context, session string) { agent.async.stop(session) })
	registry.Register(&service{agent: agent})
	providers.Follow(agent)
	skillset.Register(runner{agent})
	toolset.Register(edits{agent})
	toolset.Register(unmaking{agent})
	toolset.Register(delegates{agent})
	helpers.Register(reviews{})
	helpers.Register(sides{})
	helpers.Register(goalJudges{})
	helpers.Register(advices{})
	desktops.Register(screens{agent: agent, desktop: desktops})
	places.Register(moves{agent: agent})
	return agent
}

func (s *service) Mount(services *connect.Server) {
	agentv1connect.RegisterAgentServiceHandler(services, s)
}

// Refusal of a session that does not run on the profile a request names, else on its window's, else on the one in use: not found, the same
// as an id of no session, so a request never learns that it is there
func (a *Agent) scoped(ctx context.Context, profile, id string) error {
	_, err := a.inScope(ctx, profile, id)
	return err
}

// Record of the session of the id when it runs on the profile a request names, else on its window's, else on the one in use, refused as
// scoped refuses it
func (a *Agent) inScope(ctx context.Context, profile, id string) (*sessionsv1.Session, error) {
	settings, err := server.Profile(ctx, a.config, profile)
	if err != nil {
		return nil, err
	}
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if session.GetProfile() != settings.Profile() {
		return nil, sessions.ErrNotFound
	}
	return session, nil
}

// Run of the session of the id, which the server holds from now on, when the session runs on the profile a request names, else on its
// window's, else on the one in use; a session of another profile is not found. The record read to scope the session is the one the run
// is held from
func (a *Agent) open(ctx context.Context, profile, id string) (*run, error) {
	session, err := a.inScope(ctx, profile, id)
	if err != nil {
		return nil, err
	}
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	return a.runOf(store, session)
}

// Name of the profile a request names, else of its window's, else of the one in use
func (a *Agent) profileOf(ctx context.Context, profile string) (string, error) {
	settings, err := server.Profile(ctx, a.config, profile)
	if err != nil {
		return "", err
	}
	return settings.Profile(), nil
}

func (s *service) Close() error {
	return s.agent.Close()
}

func (s *service) Send(ctx context.Context, request *agentv1.SendRequest) (*agentv1.SendResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	if err := checkedImages(request.GetMedia()); err != nil {
		return nil, err
	}
	// The session the window leaves for this one ends here only when it is of the same profile; one of another profile ends as the app
	// exits, with the other sessions of its profile
	left := request.GetLeft()
	if left == request.GetSessionId() || left != "" && s.agent.scoped(ctx, request.GetProfile(), left) != nil {
		left = ""
	}
	if err := s.agent.freeze(ctx, request.GetSessionId(), request.GetClientEnv(), request.GetClientHost()); err != nil {
		return nil, err
	}
	if err := s.agent.launched(ctx, request.GetSessionId(), request.GetLaunch()); err != nil {
		return nil, err
	}
	r, err := s.agent.run(request.GetSessionId())
	if err != nil {
		return nil, err
	}
	if request.GetYolo() {
		if _, err := s.agent.approvals.Skip(r.sessionID(), true); err != nil {
			return nil, err
		}
	}
	r.finite.Store(request.GetFinite())
	if left != "" {
		if err := s.agent.reset(ctx, left, request.GetSessionId()); err != nil {
			return nil, err
		}
	}
	// The images of the message, such as files dropped on the terminal, go with it to the model
	err = s.agent.wrote(ctx, request.GetSessionId(), writing{text: request.GetText(), voice: request.GetVoice(), interrupted: request.GetInterrupted(),
		known: request.GetKnown(), surface: request.GetSurface(), media: request.GetMedia(), chipped: request.GetShown()})
	if err != nil {
		return nil, err
	}
	return &agentv1.SendResponse{}, nil
}

func (s *service) Finalize(ctx context.Context, request *agentv1.FinalizeRequest) (*agentv1.FinalizeResponse, error) {
	// Only sessions of the profile end; one of another profile is left as it is
	var ids []string
	for _, id := range request.GetSessionIds() {
		if s.agent.scoped(ctx, request.GetProfile(), id) == nil {
			ids = append(ids, id)
		}
	}
	return &agentv1.FinalizeResponse{Messages: s.agent.Finalize(ctx, ids, request.GetReason())}, nil
}

func (s *service) Observe(ctx context.Context, request *agentv1.ObserveRequest) (*agentv1.ObserveResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	s.agent.precommand(ctx, request.GetSessionId(), request.GetCommand(), strings.ToLower(request.GetAlias()), request.GetArgs())
	return &agentv1.ObserveResponse{}, nil
}

func (s *service) Stop(ctx context.Context, request *agentv1.StopRequest) (*agentv1.StopResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	if err := s.agent.Stop(request.GetSessionId()); err != nil {
		return nil, err
	}
	return &agentv1.StopResponse{}, nil
}

func (s *service) Watch(ctx context.Context, request *agentv1.WatchRequest, stream agentv1connect.AgentServiceWatchServerStream) error {
	r, err := s.agent.open(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return err
	}
	return s.agent.watch(ctx, r, request.GetSessionId(), request.GetClient(), stream.Send)
}

func (s *service) Live(ctx context.Context, request *agentv1.LiveRequest) (*agentv1.LiveResponse, error) {
	profile, err := s.agent.profileOf(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &agentv1.LiveResponse{Sessions: s.agent.Live(profile)}, nil
}

func (s *service) Shut(ctx context.Context, request *agentv1.ShutRequest) (*agentv1.ShutResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	if err := s.agent.Shut(request.GetSessionId()); err != nil {
		return nil, err
	}
	return &agentv1.ShutResponse{}, nil
}

func (s *service) Edit(ctx context.Context, request *agentv1.EditRequest) (*agentv1.EditResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	removed, err := s.agent.Edit(ctx, request.GetSessionId(), request.GetMessageId(), request.GetText(), request.GetInterrupted())
	if err != nil {
		if _, ok := errors.AsType[*connect.Error](err); ok {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &agentv1.EditResponse{Removed: uint32(removed)}, nil
}

func (s *service) Approve(ctx context.Context, request *agentv1.ApproveRequest) (*agentv1.ApproveResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	choice := approvals.Once
	switch request.GetScope() {
	case agentv1.ApprovalScope_APPROVAL_SCOPE_SESSION:
		choice = approvals.Session
	case agentv1.ApprovalScope_APPROVAL_SCOPE_ALWAYS:
		choice = approvals.Always
	}
	count, err := s.agent.Approve(request.GetSessionId(), approvals.Answer{ID: request.GetId(), Choice: choice, All: request.GetAll()})
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &agentv1.ApproveResponse{Count: int32(count)}, nil
}

func (s *service) Confirm(ctx context.Context, request *agentv1.ConfirmRequest) (*agentv1.ConfirmResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	ok, note, err := s.agent.Confirm(ctx, request.GetSessionId(), request.GetCommand(), request.GetDetail())
	if err != nil {
		return nil, err
	}
	return &agentv1.ConfirmResponse{Ok: ok, Note: note}, nil
}

func (s *service) Deny(ctx context.Context, request *agentv1.DenyRequest) (*agentv1.DenyResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	count, err := s.agent.Deny(request.GetSessionId(), approvals.Answer{ID: request.GetId(), All: request.GetAll(), Reason: request.GetReason()})
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &agentv1.DenyResponse{Count: int32(count)}, nil
}
