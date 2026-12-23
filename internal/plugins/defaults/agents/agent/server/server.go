package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/promptcache"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/lotekrelay/icebath/v2/pkg/pasted"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// service serves AgentService. It is only ever used by pointer, so the receipts it keeps are never copied.
type service struct {
	agent *Agent
	// Answers to the requests that carried a client-made request ID, per procedure
	keyed receipts
}

// receipts holds, per procedure that takes a client-made request ID, what the service answered the requests that carried one
// (server.Receipts), so a request sent again after its client lost the answer gets the first answer and does nothing twice.
type receipts struct {
	stop           server.Receipts[*agentv1.StopResponse]
	shut           server.Receipts[*agentv1.ShutResponse]
	renew          server.Receipts[*agentv1.RenewResponse]
	edit           server.Receipts[*agentv1.EditResponse]
	approve        server.Receipts[*agentv1.ApproveResponse]
	deny           server.Receipts[*agentv1.DenyResponse]
	confirm        server.Receipts[*agentv1.ConfirmResponse]
	answer         server.Receipts[*agentv1.AnswerResponse]
	dismiss        server.Receipts[*agentv1.DismissResponse]
	interrupt      server.Receipts[*agentv1.InterruptResponse]
	steer          server.Receipts[*agentv1.SteerResponse]
	setAccount     server.Receipts[*agentv1.SetAccountResponse]
	waitAccount    server.Receipts[*agentv1.WaitAccountResponse]
	observe        server.Receipts[*agentv1.ObserveResponse]
	setGoal        server.Receipts[*agentv1.SetGoalResponse]
	resumeGoal     server.Receipts[*agentv1.ResumeGoalResponse]
	unwaitGoal     server.Receipts[*agentv1.UnwaitGoalResponse]
	addSubgoal     server.Receipts[*agentv1.AddSubgoalResponse]
	removeSubgoal  server.Receipts[*agentv1.RemoveSubgoalResponse]
	checkFallbacks server.Receipts[*agentv1.CheckFallbacksResponse]
	addGate        server.Receipts[*agentv1.AddGateResponse]
	removeGate     server.Receipts[*agentv1.RemoveGateResponse]
	removeQueued   server.Receipts[*agentv1.RemoveQueuedResponse]
	steerQueued    server.Receipts[*agentv1.SteerQueuedResponse]
	releaseQueue   server.Receipts[*agentv1.ReleaseQueueResponse]
	oneShot        server.Receipts[*agentv1.OneShotResponse]
	attach         server.Receipts[*agentv1.AttachResponse]
	detectDrop     server.Receipts[*agentv1.DetectDropResponse]
	react          server.Receipts[*agentv1.ReactResponse]
	redirect       server.Receipts[*agentv1.RedirectResponse]
	control        server.Receipts[*agentv1.ControlResponse]
	command        server.Receipts[*agentv1.CommandResponse]
	inject         server.Receipts[*agentv1.InjectResponse]
	call           server.Receipts[*agentv1.CallResponse]
	reloadEnv      server.Receipts[*agentv1.ReloadEnvResponse]
	btw            server.Receipts[*agentv1.BtwResponse]
	background     server.Receipts[*agentv1.BackgroundResponse]
}

// once runs do for a request to profile that acts on named and carries the client-made request ID id, as Receipts.Once does: the scope
// is the profile the request resolves to and named, so a request sent again with the same ID gets the first answer, and waits for it
// while the first still runs. The work of a request with an ID runs to its end when its caller stops waiting, so the request sent again
// reads its answer. The work of a request without one runs under ctx, and runs again every time.
func once[T proto.Message](ctx context.Context, a *Agent, receipts *server.Receipts[T], profile, id string, named []string,
	do func(ctx context.Context) (T, error)) (T, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return do(ctx)
	}
	resolved, err := a.profileOf(ctx, profile)
	if err != nil {
		var zero T
		return zero, err
	}
	return receipts.Once(ctx, strings.Join(append([]string{resolved}, named...), "\x00"), id, func() (T, error) {
		return do(context.WithoutCancel(ctx))
	})
}

// following registers a provider.Follower on the provider registry without declaring provider specs.
type following struct{ provider.Follower }

func (following) Specs() []provider.Spec { return nil }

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
		touched:      map[string]map[string]time.Time{},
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
	agent.approvals.OnMode(agent.skipped)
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
	// Tell SessionService what each session this agent runs is doing now, and let a delete take out the queue of an idle one.
	stores.Register(livingSessions{agent: agent})
	stores.Register(unblocking{agent: agent})
	registry.Register(&service{agent: agent})
	providers.Register(following{agent})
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

// Guards keeps answering what a session waits on, and adding a command that runs at every turn boundary, to the user: an agent process
// calls neither.
func (s *service) Guards() map[string]string {
	return map[string]string{
		agentv1connect.AgentServiceApproveProcedure:            server.CanApprove,
		agentv1connect.AgentServiceDenyProcedure:               server.CanApprove,
		agentv1connect.AgentServiceConfirmProcedure:            server.CanApprove,
		agentv1connect.AgentServiceAnswerProcedure:             server.CanApprove,
		agentv1connect.AgentServiceDismissProcedure:            server.CanApprove,
		agentv1connect.AgentServiceAddGateProcedure:            server.CanLower,
		agentv1connect.AgentServiceSaveAliasProcedure:          server.CanLower,
		agentv1connect.AgentServiceRemoveAliasProcedure:        server.CanLower,
		agentv1connect.AgentServiceSaveQuickCommandProcedure:   server.CanLower,
		agentv1connect.AgentServiceRemoveQuickCommandProcedure: server.CanLower,
		agentv1connect.AgentServiceSavePersonalityProcedure:    server.CanLower,
		agentv1connect.AgentServiceRemovePersonalityProcedure:  server.CanLower,
	}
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

// sessionTipInProfile resolves a compacted session's stored tip before looking up a live run. Continuations are followed
// only within the same authorized profile reachable by the caller. crossed is true if the continuation moved to another profile
// (returning the requested session instead), and missing continuations also return session. Store errors are returned directly.
func sessionTipInProfile(ctx context.Context, store sessions.Store, session *sessionsv1.Session) (next *sessionsv1.Session, crossed bool, err error) {
	if session.GetEndReason() != sessions.EndCompression {
		return session, false, nil
	}
	tip, err := store.Tip(ctx, session.GetId())
	if err != nil {
		return nil, false, err
	}
	if tip == "" || tip == session.GetId() {
		return session, false, nil
	}
	next, err = store.Get(ctx, tip)
	if errors.Is(err, sessions.ErrNotFound) {
		return session, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if next.GetProfile() != session.GetProfile() || !server.Reaches(ctx, next.GetProfile()) {
		return session, true, nil
	}
	return next, false, nil
}

// tipUnread is what a request for session id is answered when the store failed to say where a compaction continued the session. The
// store's own words go to the log, and a request that was given up, or one cut short by shutdown, is answered with that instead.
func (a *Agent) tipUnread(ctx context.Context, id string, err error) error {
	switch {
	case a.ctx.Err() != nil:
		return connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
	case ctx.Err() != nil:
		return ctx.Err()
	}
	log.Warn().Str("session", id).Err(err).Msg("Could not resolve compacted session continuation")
	return connect.NewError(connect.CodeUnavailable, "The session store is busy, so the session could not be read. Try again.")
}

// continuedElsewhere rejects writes to a compacted session that continued in a profile outside the request's scope.
func continuedElsewhere() error {
	return connect.NewError(connect.CodeFailedPrecondition, "This session continued in another profile. Open it there to keep going.")
}

// currentSession authorizes the requested session and follows in-scope compaction continuations. crossed is true when a
// continuation lies outside the request's profile scope, returning the requested session instead.
func (a *Agent) currentSession(ctx context.Context, profile, id string) (session *sessionsv1.Session, crossed bool, err error) {
	session, err = a.inScope(ctx, profile, id)
	if err != nil || session.GetEndReason() != sessions.EndCompression || a.here(session.GetId()) != nil {
		return session, false, err
	}
	store, err := a.store()
	if err != nil {
		return nil, false, err
	}
	next, crossed, err := sessionTipInProfile(ctx, store, session)
	if err != nil {
		return nil, false, a.tipUnread(ctx, id, err)
	}
	return next, crossed, nil
}

// scopedTip returns the readable session ID for id in profile, following in-scope continuations or falling back to id if out of scope.
func (a *Agent) scopedTip(ctx context.Context, profile, id string) (string, error) {
	session, _, err := a.currentSession(ctx, profile, id)
	if err != nil {
		return "", err
	}
	if r := a.here(session.GetId()); r != nil {
		return r.sessionID(), nil
	}
	return session.GetId(), nil
}

// look returns the active local run for id (following in-scope compaction continuations), or a detached read-only run if inactive.
// Out-of-scope continuations are read directly from storage.
func (a *Agent) look(ctx context.Context, profile, id string) (*run, error) {
	session, _, err := a.currentSession(ctx, profile, id)
	if err != nil {
		return nil, err
	}
	if r := a.here(session.GetId()); r != nil {
		return r, nil
	}
	return a.detached(session), nil
}

// detached builds a read-only run from a stored session record without registering it locally. It reads the route the session chose
// as a run loaded from the record does (take), so what it says of the session's model is what the session uses.
func (a *Agent) detached(session *sessionsv1.Session) *run {
	id := session.GetId()
	r := &run{profile: session.GetProfile(), watchers: map[chan *agentv1.WatchResponse]*backlog{}, client: storedClient(session),
		overrides: sessions.OverridesOf(session), skills: storedSkills(session), surface: surfaceOf(session), seat: a.seatOf(nil, session, nil),
		known: session, reading: true, showing: showing{defs: a.tools}}
	if model, route, ok := storedPick(session); ok {
		r.model = model
		if route.Provider != nil {
			r.provider = *route.Provider
		}
	}
	r.mu.Named("run")
	r.session.Store(&id)
	return r
}

// readRun returns the run session id is written through when one is active here, following an in-profile compaction continuation as
// run does, or else a detached read-only run of the stored session. A command that changes nothing in the session (slash.Command
// ReadOnly) reads it through readRun, so reading never loads the session into this process: only a write loads it, through the gate
// that gives it its holder.
func (a *Agent) readRun(ctx context.Context, id string) (*run, error) {
	if r := a.here(id); r != nil {
		return r, nil
	}
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	// A session that continued in another profile is read as stored, as look reads it.
	next, _, err := sessionTipInProfile(ctx, store, session)
	if err != nil {
		return nil, a.tipUnread(ctx, id, err)
	}
	if r := a.here(next.GetId()); r != nil {
		return r, nil
	}
	return a.detached(next), nil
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
	// Terminal paste debris and hidden control characters never reach the transcript or the model.
	request.Text = pasted.Sanitize(request.GetText())
	request.Shown = pasted.Sanitize(request.GetShown())
	request.TitlePreview = pasted.Sanitize(request.GetTitlePreview())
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
	// The first message of a new session starts it, so the first send is one call.
	if strings.TrimSpace(request.GetSessionId()) == "" {
		made, err := s.started(ctx, request)
		if err != nil {
			return nil, err
		}
		request.SessionId, request.Profile = made.GetId(), made.GetProfile()
	}
	r, err := s.agent.gateSend(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	id := r.sessionID()
	// A collapsed paste names its file on this computer, so a session whose commands run in a sandbox is told where the sandbox
	// mounts it.
	if s.agent.terminal != nil {
		request.Text = s.agent.terminal.VisibleIn(s.agent.settings(r), request.GetText())
	}
	// A hidden send is text for the model, while a command is answered to the person who typed it, so it is never hidden.
	if request.GetHidden() && s.agent.commandLine(r, request.GetText()) {
		return nil, connect.NewError(connect.CodeInvalidArgument, "A slash command cannot be sent hidden. Send it without the hidden mark.")
	}
	// Staged attachments ride the message unless it is a command, which never carries any, or the client holds them back.
	var used []string
	if !request.GetKeepStaged() && !s.agent.commandLine(r, request.GetText()) {
		media, ids, err := s.agent.stagedMedia(id, request.GetStaged())
		if err != nil {
			return nil, err
		}
		if err := checkedImages(media); err != nil {
			return nil, err
		}
		request.Media, used = append(request.GetMedia(), media...), ids
	}
	taken, uiAction, err := s.send(ctx, r, request)
	if err != nil {
		return nil, err
	}
	s.agent.touch(server.WindowID(ctx), id)
	// A retry of a message the session already took carries nothing, so attachments staged since then stay for the next message.
	if taken {
		s.agent.sentStaged(id, used)
	}
	return &agentv1.SendResponse{UiAction: uiAction, SessionId: r.sessionID(), Profile: r.profileName()}, nil
}

// started makes the session a message with no session ID starts, as SessionService.Create makes one: in the folder of
// SendRequest.start or the profile's working folder, with its title and worktree, the message's client environment, and a request ID
// derived from the message's, so a message sent again after a lost answer finds the session the first one made.
func (s *service) started(ctx context.Context, request *agentv1.SendRequest) (*sessionsv1.Session, error) {
	settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	start := request.GetStart()
	directory := strings.TrimSpace(start.GetDirectory())
	if directory == "" {
		if directory, err = s.agent.sessions.Folder(settings); err != nil {
			return nil, err
		}
	}
	create := &sessionsv1.CreateRequest{Profile: settings.Profile(), Directory: directory, Source: request.GetSurface(), Title: start.GetTitle(),
		ClientHost: request.GetClientHost(), WorktreeName: start.GetWorktreeName()}
	if start != nil {
		create.Worktree = start.Worktree
	}
	if key := strings.TrimSpace(request.GetRequestId()); key != "" {
		create.RequestId = "send:" + key
	}
	if env := request.GetClientEnv(); env != nil {
		create.ClientEnv = &sessionsv1.ClientEnv{Values: env}
	}
	service, err := s.agent.sessionService()
	if err != nil {
		return nil, err
	}
	made, err := service.Create(ctx, create)
	if err != nil {
		return nil, err
	}
	return made.GetSession(), nil
}

// errNoSessionService fails a request that makes, branches or deletes a session in a server composed without its session service.
// Compose hands the service over before anything is served and its test checks the hand-over, so this is a fault of the build, which
// the agent also logs as it starts (serve).
var errNoSessionService = connect.NewError(connect.CodeInternal,
	"This icebath server was built without its session service, so it cannot make, branch or delete sessions.")

// sessionService returns the session service the agent makes, branches and deletes sessions through, as a client's request would.
func (a *Agent) sessionService() (sessionsv1connect.SessionServiceHandler, error) {
	if service := a.sessions.Service(); service != nil {
		return service, nil
	}
	return nil, errNoSessionService
}

// commandLine reports whether text is handled as a slash command, known or mistyped, instead of being sent to the model.
func (a *Agent) commandLine(r *run, text string) bool {
	text = strings.TrimSpace(text)
	if _, _, ok := a.slash.Command(a.ownSettings(r), text); ok {
		return true
	}
	word, _, _ := slash.Split(text)
	return named().MatchString(word)
}

// send validates and enqueues an incoming client message on an authorized run. It reports false, with no error, for a retry of a
// message the session already took, which changes nothing and answers with the UI action the first delivery answered with.
func (s *service) send(ctx context.Context, r *run, request *agentv1.SendRequest) (bool, *slashv1.UiAction, error) {
	// A client that lost the response sends the message again under the same key, and the session takes it once. The key is checked
	// before anything else happens, so a retry neither ends the replaced session again nor reapplies the session overrides.
	key := strings.TrimSpace(request.GetRequestId())
	if key == "" {
		return s.sendNew(ctx, r, request, key)
	}
	for {
		answer, fresh := r.sending(key)
		if fresh {
			// The first delivery runs to its end when its caller stops waiting, so the retry the caller sends reads what it came to.
			return s.sendFirst(context.WithoutCancel(ctx), r, request, key, answer)
		}
		// A retry that arrives while the first delivery is still under way waits for what it came to.
		select {
		case <-answer.done:
		case <-ctx.Done():
			return false, nil, ctx.Err()
		}
		if !answer.failed {
			var uiAction *slashv1.UiAction
			if answer.uiAction != nil {
				uiAction = proto.CloneOf(answer.uiAction)
			}
			return false, uiAction, nil
		}
		// The first delivery was refused, so this one carries the message again.
	}
}

// sendFirst delivers the first send under key and settles its answer for any retry waiting on it, as refused when the delivery never
// returned, so a waiting retry carries the message again instead of waiting for good.
func (s *service) sendFirst(ctx context.Context, r *run, request *agentv1.SendRequest, key string, answer *sentAnswer) (taken bool,
	uiAction *slashv1.UiAction, err error) {
	finished := false
	defer func() {
		if !finished {
			r.settleSend(key, answer, nil, errors.New("the send did not finish"))
			return
		}
		r.settleSend(key, answer, uiAction, err)
	}()
	taken, uiAction, err = s.sendNew(ctx, r, request, key)
	finished = true
	return taken, uiAction, err
}

// sendNew applies a message's session overrides and enqueues its text under the idempotency key, reporting false when the admission
// ledger already held the key from before a restart.
func (s *service) sendNew(ctx context.Context, r *run, request *agentv1.SendRequest, key string) (bool, *slashv1.UiAction, error) {
	// The single-turn flags are checked before anything of the message is applied (finite.go).
	flags, err := s.sendFlags(ctx, r, request)
	if err != nil {
		return false, nil, err
	}
	// Reject malformed config files for a send with session overrides unless config loading is bypassed.
	if overrides := request.GetOverrides(); overrides != nil && !overrides.GetIgnoreUserConfig() && !overrides.GetSafeMode() {
		if err := s.agent.config.In(r.profileName()).Parseable(); err != nil {
			return false, nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
	}
	// End the previous session only if it belongs to the same profile and caller.
	id := r.sessionID()
	left := request.GetLeft()
	if left != "" {
		leftTip, scopeErr := s.agent.scopedTip(ctx, request.GetProfile(), left)
		if left == id || left == request.GetSessionId() || leftTip == id || scopeErr != nil || !s.mayEnd(ctx, leftTip) {
			left = ""
		} else {
			left = leftTip
		}
	}
	// Skipping approvals lowers a protection, so a message that turns it on is held as /yolo is, before anything of the session changes.
	if request.GetYolo() && !s.agent.approvals.Skipping(s.agent.settings(r), id) {
		if err := heldBack(ctx); err != nil {
			return false, nil, err
		}
		if err := server.Demand(ctx, server.CanLower, "/yolo"); err != nil {
			return false, nil, err
		}
	}
	if err := s.agent.freeze(ctx, id, request.GetClientEnv(), request.GetClientHost()); err != nil {
		return false, nil, err
	}
	if err := s.agent.launched(ctx, id, request.GetOverrides()); err != nil {
		return false, nil, err
	}
	if request.GetYolo() {
		if _, err := s.agent.approvals.Skip(s.agent.settings(r), id, true); err != nil {
			return false, nil, err
		}
	}
	if left != "" {
		if err := s.agent.reset(ctx, left, id); err != nil {
			return false, nil, err
		}
	}
	// A message a live voice session delegated reaches the model with the live voice note.
	live := strings.EqualFold(strings.TrimSpace(request.GetSurface()), speech.LiveSurface)
	// Sanitize relay author metadata (nil for local client input).
	from := request.GetAuthor()
	author, _ := tools.CleanAuthor(from.GetId(), from.GetName(), from.GetBot(), int(from.GetHops()), "")
	// Attach message media (e.g., dropped files) before dispatching.
	var uiAction *slashv1.UiAction
	sent := writing{text: request.GetText(), voice: request.GetVoice(), interrupted: request.GetInterrupted(), cutHeard: request.GetHeard(),
		known: request.GetKnown(), surface: request.GetSurface(), media: request.GetMedia(), chipped: request.GetShown(), request: key,
		uiAction: &uiAction,
		byline: byline{author: author, unshown: request.GetHidden(), preview: previewOf(request.GetTitlePreview()), live: live,
			spoken: spokenOf(request.GetVoiceContext()), flags: flags}}
	// The message AgentService.Run sends takes a turn of its own behind any reply running, which the run follows by its ticket
	// (single.go).
	if single := singleOf(ctx); single != nil {
		sent.turn, sent.waits = single.turn, true
	}
	// A message a client sends in someone else's name is that sender's with nobody there to vouch for it, so a command in it runs
	// under the limits a run started for that sender gets (absent), whatever surface the client names.
	if author != (tools.Author{}) {
		s.agent.absent(ctx, r, id, request.GetSurface(), author, &sent)
	}
	err = s.agent.wrote(ctx, id, sent)
	if errors.Is(err, errRetried) {
		return false, nil, nil
	}
	return err == nil, uiAction, err
}

// errRetried reports that the admission ledger already took a message under the same idempotency key, so the retry queued nothing.
var errRetried = errors.New("The session already took this message.")

// sentKeysKept is how many idempotency keys of client sends a run remembers.
const sentKeysKept = 64

// sentAnswer is what a client send under an idempotency key came to. done closes once its first delivery finished, after which
// uiAction is what that delivery asked the client to show or do, and failed says the session did not take it.
type sentAnswer struct {
	done     chan struct{}
	uiAction *slashv1.UiAction
	failed   bool
}

// sending records the idempotency key of a client send and returns its answer, reporting whether the key is new to the run. A key
// the run already holds returns the answer of its first delivery, which may still be under way.
func (r *run) sending(key string) (*sentAnswer, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if answer := r.sentAnswers[key]; answer != nil {
		return answer, false
	}
	answer := &sentAnswer{done: make(chan struct{})}
	if r.sentAnswers == nil {
		r.sentAnswers = map[string]*sentAnswer{}
	}
	r.sentAnswers[key] = answer
	r.sentKeys = append(r.sentKeys, key)
	if over := len(r.sentKeys) - sentKeysKept; over > 0 {
		for _, old := range r.sentKeys[:over] {
			delete(r.sentAnswers, old)
		}
		r.sentKeys = slices.Delete(r.sentKeys, 0, over)
	}
	return answer, true
}

// settleSend settles the answer of the first delivery of a client send under key. A send the session refused was not taken, so its key is
// forgotten and the same key may carry the message again.
func (r *run) settleSend(key string, answer *sentAnswer, uiAction *slashv1.UiAction, err error) {
	r.mu.Lock()
	if err != nil {
		answer.failed = true
		if r.sentAnswers[key] == answer {
			delete(r.sentAnswers, key)
			if at := slices.Index(r.sentKeys, key); at >= 0 {
				r.sentKeys = slices.Delete(r.sentKeys, at, at+1)
			}
		}
	} else {
		answer.uiAction = uiAction
	}
	r.mu.Unlock()
	close(answer.done)
}

func (s *service) Finalize(ctx context.Context, request *agentv1.FinalizeRequest) (*agentv1.FinalizeResponse, error) {
	// Finalize only sessions belonging to the request profile that the caller may write.
	var ids []string
	for _, raw := range request.GetSessionIds() {
		if id, err := s.agent.scopedTip(ctx, request.GetProfile(), raw); err == nil && s.mayEnd(ctx, id) {
			ids = append(ids, id)
		}
	}
	return &agentv1.FinalizeResponse{Messages: s.agent.Finalize(ctx, ids, request.GetReason())}, nil
}

// mayEnd reports whether the caller has write ownership sufficient to end, reset, or finalize session id.
// Attached non-holder peer windows may collaborate in a session, never end it on the holding window. A session no run holds here
// is the caller's to end by the rules End itself applies to one (mayEndUnheld).
func (s *service) mayEnd(ctx context.Context, id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	window, own := server.WindowID(ctx), server.Own(ctx)
	canWriteRun := func(r *run) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return s.agent.mayWrite(r, window, own)
	}
	if r := s.agent.serving(ctx, id); r != nil {
		return canWriteRun(r)
	}
	store, err := s.agent.store()
	if err != nil {
		return false
	}
	tip := id
	if resolved, err := store.Tip(ctx, id); err == nil && resolved != "" {
		tip = resolved
	}
	if r := s.agent.here(tip); r != nil {
		return canWriteRun(r)
	}
	return s.agent.mayEndUnheld(ctx, tip, window) == nil
}

// Observe queues the pre_command hooks of a command a client ran itself, once per request ID.
func (s *service) Observe(ctx context.Context, request *agentv1.ObserveRequest) (*agentv1.ObserveResponse, error) {
	return once(ctx, s.agent, &s.keyed.observe, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.ObserveResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			s.agent.precommand(ctx, r.sessionID(), "", request.GetCommand(), strings.ToLower(request.GetAlias()), request.GetArgs())
			return &agentv1.ObserveResponse{}, nil
		})
}

// Stop cancels the running turn for a session owned locally, once per request ID.
func (s *service) Stop(ctx context.Context, request *agentv1.StopRequest) (*agentv1.StopResponse, error) {
	return once(ctx, s.agent, &s.keyed.stop, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.StopResponse, error) {
			session, crossed, err := s.agent.currentSession(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			if crossed {
				return nil, continuedElsewhere()
			}
			id := session.GetId()
			r := s.agent.serving(ctx, id)
			if r == nil {
				if err := s.agent.elsewhere(id); err != nil {
					return nil, err
				}
				return &agentv1.StopResponse{}, nil
			}
			if r.profileName() != session.GetProfile() {
				return nil, continuedElsewhere()
			}
			r, err = s.agent.gate(ctx, request.GetProfile(), r.sessionID())
			if err != nil {
				return nil, err
			}
			stopped, err := s.agent.stopRun(r, request.GetTurnId())
			if err != nil {
				return nil, err
			}
			return &agentv1.StopResponse{TurnId: stopped}, nil
		})
}

// Watch streams live session state, adopting orphaned sessions of interactive clients or following store updates.
func (s *service) Watch(ctx context.Context, request *agentv1.WatchRequest, stream agentv1connect.AgentServiceWatchServerStream) error {
	session, err := s.agent.inScope(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		// Follow sessions across profile renames while keeping missing sessions as not found.
		store, storeErr := s.agent.store()
		if storeErr != nil {
			return err
		}
		moved, getErr := store.Get(ctx, request.GetSessionId())
		if getErr != nil || !server.Reaches(ctx, moved.GetProfile()) {
			return err
		}
		session = moved
		server.RetargetView(ctx, moved.GetProfile(), moved.GetId())
	}
	from := replayCursor{sequence: request.GetAfterSequence(), epoch: request.GetEpoch()}
	return s.agent.watchSession(ctx, session, server.WindowID(ctx), err == nil, from, s.agent.spoken(ctx, stream.Send))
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
	if request.GetMineOnly() {
		live = slices.DeleteFunc(live, func(session *agentv1.LiveSession) bool { return !session.GetMine() && !session.GetTouched() })
	}
	if live, err = s.agent.livePicked(ctx, live, request.GetWorkspace(), int(request.GetLimit()), request.GetPicker()); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, "The running sessions could not be listed: "+strs.Sentence(err.Error()))
	}
	return &agentv1.LiveResponse{Sessions: live}, nil
}

// Busy counts the sessions running a turn, the sessions waiting for the user, and the subagents running, among the sessions the
// caller reaches, for a client that checks what it leaves behind before it moves to another server.
func (s *service) Busy(ctx context.Context) server.Work {
	var work server.Work
	live, err := s.agent.liveIn(ctx, "", server.WindowID(ctx), server.Own(ctx))
	if err != nil {
		return work
	}
	for _, session := range live {
		switch {
		case session.GetWaiting():
			work.Waiting++
		case session.GetBusy() && session.GetRelation() == "subagent":
			work.Subagents++
		case session.GetBusy():
			work.Working++
		}
	}
	return work
}

func (s *service) Ongoing(ctx context.Context, _ *agentv1.OngoingRequest, stream agentv1connect.AgentServiceOngoingServerStream) error {
	return s.agent.followOngoing(ctx, server.WindowID(ctx), server.Own(ctx), func(sessions []*agentv1.LiveSession) error {
		return stream.Send(&agentv1.OngoingResponse{Sessions: sessions})
	})
}

// Shut closes a session this process runs, once per request ID.
func (s *service) Shut(ctx context.Context, request *agentv1.ShutRequest) (*agentv1.ShutResponse, error) {
	return once(ctx, s.agent, &s.keyed.shut, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.ShutResponse, error) {
			id, err := s.agent.scopedTip(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			if s.agent.here(id) != nil {
				r, err := s.agent.gateEnd(ctx, request.GetProfile(), id)
				if err != nil {
					return nil, err
				}
				id = r.sessionID()
			}
			if request.GetIdle() {
				if err := s.agent.ShutIdle(id); err != nil {
					return nil, err
				}
				return &agentv1.ShutResponse{}, nil
			}
			if err := s.agent.Shut(id); err != nil {
				return nil, err
			}
			return &agentv1.ShutResponse{}, nil
		})
}

func (s *service) End(ctx context.Context, request *agentv1.EndRequest) (*agentv1.EndResponse, error) {
	id, err := s.agent.scopedTip(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	// A session no run holds here is ended under the checks that keep a second writer out of it, which never end a session another
	// live process runs or one a connected window still claims.
	if s.agent.here(id) == nil {
		if err := s.agent.mayEndUnheld(ctx, id, server.WindowID(ctx)); err != nil {
			return nil, err
		}
		messages, held, err := s.agent.endUnheld(ctx, id)
		if err != nil {
			return nil, err
		}
		if !held {
			return &agentv1.EndResponse{Messages: messages}, nil
		}
	}
	// Require write access before ending an active session.
	r, err := s.agent.gateEnd(ctx, request.GetProfile(), id)
	if err != nil {
		return nil, err
	}
	messages, err := s.agent.End(ctx, r.sessionID())
	if err != nil {
		return nil, err
	}
	return &agentv1.EndResponse{Messages: messages}, nil
}

// Edit rewinds the session to a message of the person's and sends its replacement, once per request ID.
func (s *service) Edit(ctx context.Context, request *agentv1.EditRequest) (*agentv1.EditResponse, error) {
	request.Text = pasted.Sanitize(request.GetText())
	return once(ctx, s.agent, &s.keyed.edit, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.EditResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			removed, hint, err := s.agent.edit(ctx, r.sessionID(), request.GetMessageId(), request.GetText(), request.GetInterrupted(),
				request.GetHeard())
			if err != nil {
				if _, ok := errors.AsType[*connect.Error](err); ok {
					return nil, err
				}
				return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
			}
			s.agent.touch(server.WindowID(ctx), r.sessionID())
			return &agentv1.EditResponse{Removed: uint32(removed), UndoHint: hint}, nil
		})
}

// Approve answers approval prompts of the session, once per request ID.
func (s *service) Approve(ctx context.Context, request *agentv1.ApproveRequest) (*agentv1.ApproveResponse, error) {
	return once(ctx, s.agent, &s.keyed.approve, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.ApproveResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			choice := approvals.Once
			switch request.GetScope() {
			case agentv1.ApprovalScope_APPROVAL_SCOPE_SESSION:
				choice = approvals.Session
			case agentv1.ApprovalScope_APPROVAL_SCOPE_ALWAYS:
				choice = approvals.Always
			}
			count, err := s.agent.Approve(ctx, r.sessionID(), approvals.Answer{ID: request.GetId(), Choice: choice, All: request.GetAll()})
			if err != nil {
				return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
			}
			return &agentv1.ApproveResponse{Count: int32(count)}, nil
		})
}

// Confirm asks the person to confirm a destructive command, once per request ID.
func (s *service) Confirm(ctx context.Context, request *agentv1.ConfirmRequest) (*agentv1.ConfirmResponse, error) {
	return once(ctx, s.agent, &s.keyed.confirm, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.ConfirmResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			ok, note, err := s.agent.Confirm(ctx, r.sessionID(), request.GetCommand(), request.GetDetail())
			if err != nil {
				return nil, err
			}
			return &agentv1.ConfirmResponse{Ok: ok, Note: note}, nil
		})
}

// Deny refuses approval prompts of the session, once per request ID.
func (s *service) Deny(ctx context.Context, request *agentv1.DenyRequest) (*agentv1.DenyResponse, error) {
	return once(ctx, s.agent, &s.keyed.deny, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.DenyResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			count, err := s.agent.Deny(r.sessionID(), approvals.Answer{ID: request.GetId(), All: request.GetAll(), Reason: request.GetReason()})
			if err != nil {
				return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
			}
			return &agentv1.DenyResponse{Count: int32(count)}, nil
		})
}

// OneShot runs a single model call outside any session transcript, once per request ID.
func (s *service) OneShot(ctx context.Context, request *agentv1.OneShotRequest) (*agentv1.OneShotResponse, error) {
	return once(ctx, s.agent, &s.keyed.oneShot, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.OneShotResponse, error) {
			return s.agent.OneShot(ctx, request)
		})
}

// ContextView returns token usage details and /context breakdown for a session.
func (s *service) ContextView(ctx context.Context, request *agentv1.ContextViewRequest) (*agentv1.ContextViewResponse, error) {
	id, err := s.agent.scopedTip(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return s.agent.ContextView(ctx, id, request.GetAll())
}

// Worktrees returns git worktree information for the session and its subagents.
func (s *service) Worktrees(ctx context.Context, request *agentv1.WorktreesRequest) (*agentv1.WorktreesResponse, error) {
	return s.agent.Worktrees(ctx, request)
}
