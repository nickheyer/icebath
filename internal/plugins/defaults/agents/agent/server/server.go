package server

import (
	"context"
	"errors"
	"slices"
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
	"github.com/nickheyer/icebath/v2/internal/promptcache"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/pasted"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
		rechecks:     make(chan struct{}, 1),
	}
	agent.mu.Named("agent")
	agent.ongoing.mu.Named("ongoing")
	agent.listings.mu.Named("listings")
	agent.async = newDelegations(agent)
	// Forward tool-emitted notices to open session runs until the agent shuts down.
	stop := agent.tools.Hear(agent.queueLive)
	context.AfterFunc(agent.ctx, stop)
	agent.cache = promptcache.New(ctx, cfg, catalog.Host(), catalog.Host(), cacheOwner{agent})
	agent.guard(cfg)
	agent.approvals.OnYolo(agent.skipped)
	creds.Counting(agent.seated)
	stores.OnStart(agent.serve)
	// Enforce write ownership so concurrent clients cannot mutate a session held by another active client.
	stores.Guarding(agent.writable)
	// Release local runs and background subagents on session close or deletion, pruning cached remains on delete.
	stores.OnRelease(func(ctx context.Context, session string) {
		agent.async.stop(session)
		if r := agent.here(session); r != nil {
			agent.close(r, "")
		}
		if store, err := agent.store(); err == nil {
			if _, err := store.Get(ctx, session); errors.Is(err, sessions.ErrNotFound) {
				agent.mu.Lock()
				delete(agent.life.remains, session)
				agent.mu.Unlock()
			}
		}
	})
	// Re-check session ownership and reclaim lapsed sessions when ownership changes.
	stores.OnOwning(func() {
		agent.recheckOwners()
		// Wake auto-resume scheduler in case a newly claimed parent session has pending subagents.
		agent.async.auto.rouse()
	})
	// Publish a session's controls to its watchers when a registrant changes an automation on it.
	stores.OnAutomated(agent.automated)
	// Clean up or move per-session spawn-tree directories on delete, prune, or profile rename.
	stores.Register(treeFolders{})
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

// scoped verifies that session id belongs to profile, returning ErrNotFound otherwise.
func (a *Agent) scoped(ctx context.Context, profile, id string) error {
	_, err := a.inScope(ctx, profile, id)
	return err
}

// inScope loads session and verifies it belongs to the resolved request profile.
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

// look returns the active local run for id, or a detached read-only run if inactive.
func (a *Agent) look(ctx context.Context, profile, id string) (*run, error) {
	session, err := a.inScope(ctx, profile, id)
	if err != nil {
		return nil, err
	}
	if r := a.here(id); r != nil {
		return r, nil
	}
	return a.detached(session), nil
}

// detached builds a read-only run from a stored session record without registering it locally.
func (a *Agent) detached(session *sessionsv1.Session) *run {
	id := session.GetId()
	r := &run{profile: session.GetProfile(), watchers: map[chan *agentv1.WatchResponse]*backlog{}, client: storedClient(session),
		overrides: sessions.OverridesOf(session), skills: storedSkills(session), surface: surfaceOf(session), seat: a.seatOf(nil, session, nil),
		known: session, reading: true, showing: showing{defs: a.tools}}
	r.mu.Named("run")
	r.session.Store(&id)
	return r
}

// seated counts active non-ended sessions per provider account across the profile for round-robin seat assignment.
func (a *Agent) seated(ctx context.Context, profile, provider string) (map[string]int, error) {
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	owned, err := store.Owned(ctx, profile)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for _, session := range owned {
		if session.GetEnded() != nil {
			continue
		}
		if account := seatsOf(session)[provider]; account != "" {
			counts[account]++
		}
	}
	return counts, nil
}

// profileOf resolves the effective profile name from the request or ambient context.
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
	// Terminal paste debris never reaches the transcript or the model.
	request.Text = pasted.Sanitize(request.GetText())
	if err := checkedImages(request.GetMedia()); err != nil {
		return nil, err
	}
	// Only the relay builds an author in this process. A client over the network that names one claims to be someone else.
	if request.GetAuthor() != nil && !server.Own(ctx) {
		return nil, connect.NewError(connect.CodePermissionDenied, "A message author is set by icebath for relayed messages, never by a client.")
	}
	// Spoken context belongs to a message a live voice session delegated, and only there does it reach the model.
	if strings.TrimSpace(request.GetVoiceContext()) != "" && !strings.EqualFold(strings.TrimSpace(request.GetSurface()), speech.LiveSurface) {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Spoken context is only accepted from a live voice session.")
	}
	r, err := s.agent.gateSend(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	// A hidden send is text for the model; a command is answered to the person who typed it, so it is never hidden.
	if request.GetHidden() && s.agent.commandLine(r, request.GetText()) {
		return nil, connect.NewError(connect.CodeInvalidArgument, "A slash command cannot be sent hidden. Send it without the hidden mark.")
	}
	// Staged attachments ride the message unless it is a command, which never carries any, or the client holds them back.
	var used []string
	if !request.GetKeepStaged() && !s.agent.commandLine(r, request.GetText()) {
		media, ids, err := s.agent.stagedMedia(request.GetSessionId(), request.GetStaged())
		if err != nil {
			return nil, err
		}
		if err := checkedImages(media); err != nil {
			return nil, err
		}
		request.Media, used = append(request.GetMedia(), media...), ids
	}
	taken, err := s.send(ctx, r, request)
	if err != nil {
		return nil, err
	}
	// A retry of a message the session already took carries nothing, so attachments staged since then stay for the next message.
	if taken {
		s.agent.sentStaged(request.GetSessionId(), used)
	}
	return &agentv1.SendResponse{}, nil
}

// commandLine reports whether text is handled as a slash command, known or mistyped, instead of being sent to the model.
func (a *Agent) commandLine(r *run, text string) bool {
	text = strings.TrimSpace(text)
	if _, _, ok := a.slash.Command(a.ownSettings(r), text); ok {
		return true
	}
	word, _, _ := slash.Split(text)
	return named.MatchString(word)
}

// send validates and enqueues an incoming client message on an authorized run. It reports false, with no error, for a retry of a
// message the session already took, which changes nothing.
func (s *service) send(ctx context.Context, r *run, request *agentv1.SendRequest) (bool, error) {
	// A client that lost the response sends the message again under the same key, and the session takes it once. The key is checked
	// before anything else happens, so a retry neither ends the replaced session again nor reapplies the launch settings.
	key := strings.TrimSpace(request.GetRequestId())
	if key != "" && !r.sending(key) {
		return false, nil
	}
	taken, err := s.sendNew(ctx, r, request, key)
	if key != "" && err != nil {
		// A refused message was not taken, so the same key may carry it again.
		r.unsent(key)
	}
	return taken, err
}

// sendNew applies a message's launch settings and enqueues its text under the idempotency key, reporting false when the admission
// ledger already held the key from before a restart.
func (s *service) sendNew(ctx context.Context, r *run, request *agentv1.SendRequest, key string) (bool, error) {
	// The single-turn flags are checked before anything of the message is applied (finite.go).
	flags, err := s.sendFlags(ctx, r, request)
	if err != nil {
		return false, err
	}
	// Reject malformed config files for CLI runs unless config loading is bypassed.
	if launch := request.GetLaunch(); launch != nil && !launch.GetIgnoreUserConfig() && !launch.GetSafeMode() {
		if err := s.agent.config.In(r.profileName()).Parseable(); err != nil {
			return false, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
	}
	// End the previous session only if it belongs to the same profile and caller.
	left := request.GetLeft()
	if left == request.GetSessionId() || left != "" && (s.agent.scoped(ctx, request.GetProfile(), left) != nil || !s.mayEnd(ctx, left)) {
		left = ""
	}
	if err := s.agent.freeze(ctx, request.GetSessionId(), request.GetClientEnv(), request.GetClientHost()); err != nil {
		return false, err
	}
	if err := s.agent.launched(ctx, request.GetSessionId(), request.GetLaunch()); err != nil {
		return false, err
	}
	if request.GetYolo() {
		if _, err := s.agent.approvals.Skip(r.sessionID(), true); err != nil {
			return false, err
		}
	}
	if left != "" {
		if err := s.agent.reset(ctx, left, request.GetSessionId()); err != nil {
			return false, err
		}
	}
	// A message a live voice session delegated reaches the model with the live voice note.
	live := strings.EqualFold(strings.TrimSpace(request.GetSurface()), speech.LiveSurface)
	// Sanitize relay author metadata (nil for local client input).
	from := request.GetAuthor()
	author, _ := tools.CleanAuthor(from.GetId(), from.GetName(), from.GetBot(), int(from.GetHops()), "")
	// Attach message media (e.g., dropped files) before dispatching.
	err = s.agent.wrote(ctx, request.GetSessionId(), writing{text: request.GetText(), voice: request.GetVoice(), interrupted: request.GetInterrupted(),
		known: request.GetKnown(), surface: request.GetSurface(), media: request.GetMedia(), chipped: request.GetShown(), request: key,
		byline: byline{author: author, unshown: request.GetHidden(), preview: previewOf(request.GetTitlePreview()), live: live,
			spoken: spokenOf(request.GetVoiceContext()), flags: flags}})
	if errors.Is(err, errRetried) {
		return false, nil
	}
	return err == nil, err
}

// errRetried reports that the admission ledger already took a message under the same idempotency key, so the retry queued nothing.
var errRetried = errors.New("The session already took this message.")

// sentKeysKept is how many idempotency keys of client sends a run remembers.
const sentKeysKept = 64

// sending records the idempotency key of a client send and reports whether it is new to the run.
func (r *run) sending(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if slices.Contains(r.sentKeys, key) {
		return false
	}
	r.sentKeys = append(r.sentKeys, key)
	if over := len(r.sentKeys) - sentKeysKept; over > 0 {
		r.sentKeys = slices.Delete(r.sentKeys, 0, over)
	}
	return true
}

// unsent forgets the idempotency key of a send the session did not take.
func (r *run) unsent(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if at := slices.Index(r.sentKeys, key); at >= 0 {
		r.sentKeys = slices.Delete(r.sentKeys, at, at+1)
	}
}

func (s *service) Finalize(ctx context.Context, request *agentv1.FinalizeRequest) (*agentv1.FinalizeResponse, error) {
	// Finalize only sessions belonging to the request profile that the caller may write.
	var ids []string
	for _, id := range request.GetSessionIds() {
		if s.agent.scoped(ctx, request.GetProfile(), id) == nil && s.mayEnd(ctx, id) {
			ids = append(ids, id)
		}
	}
	return &agentv1.FinalizeResponse{Messages: s.agent.Finalize(ctx, ids, request.GetReason())}, nil
}

// mayEnd reports whether the caller may end session id without claiming ownership.
func (s *service) mayEnd(ctx context.Context, id string) bool {
	r := s.agent.here(id)
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return s.agent.mayWrite(r, server.WindowID(ctx), server.Own(ctx))
}

func (s *service) Observe(ctx context.Context, request *agentv1.ObserveRequest) (*agentv1.ObserveResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	s.agent.precommand(ctx, request.GetSessionId(), request.GetCommand(), strings.ToLower(request.GetAlias()), request.GetArgs())
	return &agentv1.ObserveResponse{}, nil
}

// Stop cancels the running turn for a session owned locally.
func (s *service) Stop(ctx context.Context, request *agentv1.StopRequest) (*agentv1.StopResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	if s.agent.here(request.GetSessionId()) == nil {
		if err := s.agent.elsewhere(request.GetSessionId()); err != nil {
			return nil, err
		}
		return &agentv1.StopResponse{}, nil
	}
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	stopped, err := s.agent.StopTurn(request.GetSessionId(), request.GetTurnId())
	if err != nil {
		return nil, err
	}
	return &agentv1.StopResponse{TurnId: stopped}, nil
}

// Watch streams live session state, adopting orphaned terminal sessions or following store updates.
func (s *service) Watch(ctx context.Context, request *agentv1.WatchRequest, stream agentv1connect.AgentServiceWatchServerStream) error {
	session, err := s.agent.inScope(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		// Follow sessions across profile renames while keeping missing sessions as not found.
		store, storeErr := s.agent.store()
		if storeErr != nil {
			return err
		}
		moved, getErr := store.Get(ctx, request.GetSessionId())
		if getErr != nil {
			return getErr
		}
		session = moved
	}
	from := replayCursor{sequence: request.GetAfterSequence(), epoch: request.GetEpoch()}
	return s.agent.watchSession(ctx, session, server.WindowID(ctx), err == nil, from, stream.Send)
}

func (s *service) Live(ctx context.Context, request *agentv1.LiveRequest) (*agentv1.LiveResponse, error) {
	profile, err := s.agent.profileOf(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	live, err := s.agent.liveIn(ctx, profile, server.WindowID(ctx), server.Own(ctx))
	if err != nil {
		// Fail the RPC rather than sending a partial session list so clients keep their cached list (I2).
		return nil, connect.NewError(connect.CodeUnavailable, "The running sessions could not be listed: "+strs.Sentence(err.Error()))
	}
	if live, err = s.agent.livePicked(ctx, live, request.GetWorkspace(), int(request.GetLimit()), request.GetPicker()); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, "The running sessions could not be listed: "+strs.Sentence(err.Error()))
	}
	return &agentv1.LiveResponse{Sessions: live}, nil
}

func (s *service) Ongoing(ctx context.Context, _ *agentv1.OngoingRequest, stream agentv1connect.AgentServiceOngoingServerStream) error {
	return s.agent.followOngoing(ctx, server.WindowID(ctx), server.Own(ctx), func(sessions []*agentv1.LiveSession) error {
		return stream.Send(&agentv1.OngoingResponse{Sessions: sessions})
	})
}

func (s *service) Shut(ctx context.Context, request *agentv1.ShutRequest) (*agentv1.ShutResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	if s.agent.here(request.GetSessionId()) != nil {
		if _, err := s.agent.gateEnd(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
			return nil, err
		}
	}
	if request.GetIdle() {
		if err := s.agent.ShutIdle(request.GetSessionId()); err != nil {
			return nil, err
		}
		return &agentv1.ShutResponse{}, nil
	}
	if err := s.agent.Shut(request.GetSessionId()); err != nil {
		return nil, err
	}
	return &agentv1.ShutResponse{}, nil
}

func (s *service) End(ctx context.Context, request *agentv1.EndRequest) (*agentv1.EndResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	// A session no run holds here is ended under the checks that keep a second writer out of it, which never end a session another
	// live process runs.
	if s.agent.here(request.GetSessionId()) == nil {
		messages, held, err := s.agent.endUnheld(ctx, request.GetSessionId())
		if err != nil {
			return nil, err
		}
		if !held {
			return &agentv1.EndResponse{Messages: messages}, nil
		}
	}
	// Require write access before ending an active session.
	if _, err := s.agent.gateEnd(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	messages, err := s.agent.End(ctx, request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return &agentv1.EndResponse{Messages: messages}, nil
}

func (s *service) Edit(ctx context.Context, request *agentv1.EditRequest) (*agentv1.EditResponse, error) {
	request.Text = pasted.Sanitize(request.GetText())
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	removed, hint, err := s.agent.edit(ctx, request.GetSessionId(), request.GetMessageId(), request.GetText(), request.GetInterrupted())
	if err != nil {
		if _, ok := errors.AsType[*connect.Error](err); ok {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &agentv1.EditResponse{Removed: uint32(removed), UndoHint: hint}, nil
}

func (s *service) Approve(ctx context.Context, request *agentv1.ApproveRequest) (*agentv1.ApproveResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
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
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	ok, note, err := s.agent.Confirm(ctx, request.GetSessionId(), request.GetCommand(), request.GetDetail())
	if err != nil {
		return nil, err
	}
	return &agentv1.ConfirmResponse{Ok: ok, Note: note}, nil
}

func (s *service) Deny(ctx context.Context, request *agentv1.DenyRequest) (*agentv1.DenyResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	count, err := s.agent.Deny(request.GetSessionId(), approvals.Answer{ID: request.GetId(), All: request.GetAll(), Reason: request.GetReason()})
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &agentv1.DenyResponse{Count: int32(count)}, nil
}

// OneShot runs a single model call outside any session transcript.
func (s *service) OneShot(ctx context.Context, request *agentv1.OneShotRequest) (*agentv1.OneShotResponse, error) {
	return s.agent.OneShot(ctx, request)
}

// ContextView returns token usage details and /context breakdown for a session.
func (s *service) ContextView(ctx context.Context, request *agentv1.ContextViewRequest) (*agentv1.ContextViewResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	return s.agent.ContextView(ctx, request.GetSessionId(), request.GetAll())
}

// Worktrees returns git worktree information for the session and its subagents.
func (s *service) Worktrees(ctx context.Context, request *agentv1.WorktreesRequest) (*agentv1.WorktreesResponse, error) {
	return s.agent.Worktrees(ctx, request)
}
