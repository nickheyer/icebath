package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	agentusage "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/usage"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/pasted"
)

// lookAtMedia is the message of a run that sends images without words.
const lookAtMedia = "Look at the attached images."

// chainLimit bounds how many sessions a run's usage follows back through the context compactions that continued its session.
const chainLimit = 100

// What a run that ended waiting for input waits for (RunResult.waiting_on).
const (
	waitingApproval  = "approval"
	waitingQuestions = "questions"
)

// singleKey marks the context of the message AgentService.Run sends, which the send reads (sendFlags, sendNew).
type singleKey struct{}

// single is what Run tells the send of its message: whether the message's turn runs unattended, whether the run made the session,
// and the ticket the message's turn reports its start and end on.
type single struct {
	unattended, made bool
	turn             *ticket
}

// singling marks ctx as the context of the message Run sends.
func singling(ctx context.Context, s *single) context.Context {
	return context.WithValue(ctx, singleKey{}, s)
}

// singleOf returns what Run told the send in ctx, or nil for a message no run sent.
func singleOf(ctx context.Context) *single {
	s, _ := ctx.Value(singleKey{}).(*single)
	return s
}

// Run runs one message to completion and streams the events of its turn. It finds or makes the session, sets the model, provider and
// effort the request names, sends the message through the path a client's message takes as a single-turn message with a turn of its
// own, follows that turn and the work it started until the session goes idle, and ends with the run's result. A session the run made
// is left once the run ends, unless it waits for input.
func (s *service) Run(ctx context.Context, request *agentv1.RunRequest, stream agentv1connect.AgentServiceRunServerStream) error {
	return s.runTo(ctx, request, stream.Send)
}

// runTo runs request as Run does and hands each event of the run to send.
func (s *service) runTo(ctx context.Context, request *agentv1.RunRequest, send func(*agentv1.RunEvent) error) error {
	began := time.Now()
	if err := checkedImages(request.GetMedia()); err != nil {
		return err
	}
	text := pasted.Sanitize(request.GetText())
	if strings.TrimSpace(text) == "" {
		if len(request.GetMedia()) == 0 {
			return connect.NewError(connect.CodeInvalidArgument, "A run needs a message. Send text, images or both.")
		}
		text = lookAtMedia
	}
	unattended := request.GetUnattended()
	if unattended && !nativeOwner(ctx) {
		return foreignUnattended()
	}
	settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
	if err != nil {
		return err
	}
	on := runSurface(request)
	session, made, err := s.runSession(ctx, settings, request, on)
	if err != nil {
		return err
	}
	o := &solo{s: s, quiet: request.GetQuiet(), profile: settings.Profile(), made: made}
	// A session the run made is left on every way out, unless the run waits for input in it.
	defer o.abandon(ctx, session.GetId())
	r, err := s.agent.gateSend(ctx, o.profile, session.GetId())
	if err != nil {
		return err
	}
	o.r = r
	id := r.sessionID()
	if unattended {
		if err := s.unattendedRun(ctx, r, made); err != nil {
			return err
		}
	}
	if err := s.hold(ctx, id, request); err != nil {
		return err
	}
	o.before = s.agent.baselineOf(ctx, id)
	o.watch()
	defer o.unwatch()
	started := &agentv1.RunStarted{SessionId: id, Profile: o.profile, Created: made}
	if chat, err := s.agent.Chat(ctx, id, o.profile); err == nil {
		started.Provider, started.Model, o.model = chat.GetProvider(), chat.GetModel(), chat.GetModel()
	}
	if err := send(&agentv1.RunEvent{Event: &agentv1.RunEvent_Started{Started: started}}); err != nil {
		return err
	}
	o.deliver = s.agent.spoken(ctx, func(event *agentv1.WatchResponse) error {
		return send(&agentv1.RunEvent{Event: &agentv1.RunEvent_Watched{Watched: event}})
	})
	// A collapsed paste names its file on this computer, so a session whose commands run in a sandbox is told where the sandbox mounts it.
	if s.agent.terminal != nil {
		text = s.agent.terminal.VisibleIn(s.agent.settings(r), text)
	}
	o.line, _, _ = strings.Cut(strings.TrimSpace(text), "\n")
	o.line = strings.TrimSpace(o.line)
	o.ticket(r)
	// What the watcher held before the message belongs to the work that ran before it.
	backlogged(r, o.behind)
	// A stream that ended before the message went sends nothing.
	if err := ctx.Err(); err != nil {
		return err
	}
	sending := singling(ctx, &single{unattended: unattended, made: made, turn: o.turn})
	if _, _, err := s.send(sending, r, &agentv1.SendRequest{SessionId: id, Profile: o.profile, Text: text, Media: request.GetMedia(),
		Overrides: request.GetOverrides(), Yolo: request.GetYolo(), Finite: true, Launched: request.GetLaunched(), Surface: on,
		ClientEnv: request.GetClientEnv(), ClientHost: request.GetClientHost(), RequestId: request.GetRequestId()}); err != nil {
		return err
	}
	s.agent.touch(server.WindowID(ctx), id)
	o.ticketed = o.turn.owner.Load() != nil
	over := false
	if !o.ticketed {
		over = o.sent(ctx)
	}
	if !over && !o.follow(ctx.Done()) {
		o.interrupt(ctx)
	}
	// The run's own work is over: what follows reads and ends the session whatever became of the stream.
	done := context.WithoutCancel(ctx)
	result := o.result(done, began)
	o.unwatch()
	result.Ended = o.leave(done, result.GetSessionId())
	if err := send(&agentv1.RunEvent{Event: &agentv1.RunEvent_Result{Result: result}}); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

// runSurface returns the surface a run's session is made on and its message is sent as: the one the request names, else "oneshot" for an
// unattended run and "cli" for any other.
func runSurface(request *agentv1.RunRequest) string {
	if on := strings.ToLower(strings.TrimSpace(request.GetSurface())); on != "" {
		return on
	}
	if request.GetUnattended() {
		return surface.Oneshot
	}
	return surface.CLI
}

// runSession finds the session a run sends to, or makes one, and reports whether the run made it. The request names the session one
// way at most: by ID, by reference, as the newest of its folder, or by title. A session a compaction continued is followed to its newest
// segment, which must lie in the request's profile.
func (s *service) runSession(ctx context.Context, settings *config.Config, request *agentv1.RunRequest, on string) (*sessionsv1.Session,
	bool, error) {
	id, ref, title := strings.TrimSpace(request.GetSessionId()), strings.TrimSpace(request.GetRef()), strings.TrimSpace(request.GetContinueTitle())
	named := 0
	for _, given := range []bool{id != "", ref != "", request.GetContinueLatest(), title != ""} {
		if given {
			named++
		}
	}
	switch {
	case named > 1:
		return nil, false, connect.NewError(connect.CodeInvalidArgument, "A run names its session one way: session_id, ref, "+
			"continue_latest or continue_title. Keep one of them.")
	case request.GetCreateIfMissing() && title == "":
		return nil, false, connect.NewError(connect.CodeInvalidArgument, "create_if_missing makes a session with the title continue_title "+
			"names. Set continue_title, or leave create_if_missing out.")
	case named == 1 && request.GetWorktree() && title == "":
		return nil, false, connect.NewError(connect.CodeInvalidArgument, "A worktree is made only for a new session. Leave worktree out "+
			"when the run sends to an existing session.")
	}
	profile := settings.Profile()
	store, err := s.agent.store()
	if err != nil {
		return nil, false, err
	}
	var found *sessionsv1.Session
	switch {
	case id != "":
		found, err = s.agent.inScope(ctx, profile, id)
	case request.GetContinueLatest() || strings.EqualFold(ref, "latest"):
		found, err = s.agent.latestIn(ctx, store, settings, request.GetDirectory())
	case ref != "":
		found, err = store.Resolve(ctx, profile, ref)
		if errors.Is(err, sessions.ErrNotFound) {
			return nil, false, connect.NewError(connect.CodeNotFound, fmt.Sprintf("No session in %s matches %q. Check the reference, or "+
				"leave ref out to start a new session.", profile, ref))
		}
	case title != "":
		found, err = store.Titled(ctx, profile, title)
		if errors.Is(err, sessions.ErrNotFound) {
			if !request.GetCreateIfMissing() {
				return nil, false, connect.NewError(connect.CodeNotFound, fmt.Sprintf("No session in %s has the title %q. Set "+
					"create_if_missing to start a session with that title.", profile, title))
			}
			return s.makeRun(ctx, settings, request, on, title)
		}
		if err == nil && request.GetWorktree() {
			return nil, false, connect.NewError(connect.CodeInvalidArgument, "A worktree is made only for a new session, and a session "+
				"has the title "+title+" already. Leave worktree out, or name a title no session has.")
		}
	default:
		return s.makeRun(ctx, settings, request, on, "")
	}
	if err != nil {
		return nil, false, err
	}
	if found.GetProfile() != profile {
		return nil, false, sessions.ErrNotFound
	}
	tip, crossed, err := s.agent.currentSession(ctx, profile, found.GetId())
	switch {
	case err != nil:
		return nil, false, err
	case crossed:
		return nil, false, continuedElsewhere()
	}
	return tip, false, nil
}

// makeRun makes the session of a run, with title when one is given, in the run's folder. A run with a request ID makes its session under
// that key, so the same run sent again finds the session the first one made.
func (s *service) makeRun(ctx context.Context, settings *config.Config, request *agentv1.RunRequest, on, title string) (*sessionsv1.Session,
	bool, error) {
	dir, err := s.agent.runFolder(settings, request.GetDirectory())
	if err != nil {
		return nil, false, err
	}
	create := &sessionsv1.CreateRequest{Profile: settings.Profile(), Directory: dir, Source: on, Title: title,
		ClientHost: request.GetClientHost(), Worktree: request.Worktree}
	if env := request.GetClientEnv(); len(env) > 0 {
		create.ClientEnv = &sessionsv1.ClientEnv{Values: env}
	}
	if key := strings.TrimSpace(request.GetRequestId()); key != "" {
		create.RequestId = "run:" + key
	}
	service, err := s.agent.sessionService()
	if err != nil {
		return nil, false, err
	}
	made, err := service.Create(ctx, create)
	if err != nil {
		return nil, false, err
	}
	return made.GetSession(), true, nil
}

// runFolder returns the folder a run names, or the profile's working folder when it names none.
func (a *Agent) runFolder(settings *config.Config, dir string) (string, error) {
	if dir = strings.TrimSpace(dir); dir != "" {
		return dir, nil
	}
	return a.sessions.Folder(settings)
}

// latestIn returns the newest session of the profile whose folder lies in dir, or in the profile's working folder when dir is empty. It
// leaves out the sessions icebath runs for scheduled jobs, subagents and the task board, which a person does not continue, as
// SessionService.Continue does.
func (a *Agent) latestIn(ctx context.Context, store sessions.Store, settings *config.Config, dir string) (*sessionsv1.Session, error) {
	folder, err := a.runFolder(settings, dir)
	if err != nil {
		return nil, err
	}
	listed, _, err := store.List(ctx, &sessionsv1.Filter{Profile: settings.Profile(), Limit: 1, WorkspaceKey: workspaceOf(ctx, folder),
		ExcludeSources: []string{surface.Cron, surface.Subagent, surface.Kanban}})
	if err != nil {
		return nil, err
	}
	if len(listed) == 0 {
		return nil, connect.NewError(connect.CodeNotFound, "No session works in "+fsx.Tilde(folder)+", so there is none to continue. "+
			"Start a new session instead.")
	}
	return listed[0], nil
}

// workspaceOf returns the workspace of folder on this computer, as SessionService matches a folder: the git checkout root that holds it,
// else the folder itself.
func workspaceOf(ctx context.Context, folder string) string {
	folder = filepath.Clean(fsx.ExpandHome(strings.TrimSpace(folder)))
	return cmp.Or(git.Root(ctx, folder, nil), folder)
}

// hold sets the provider, model and effort a run names on session id before its message is sent, as SetModel and SetEffort set them. A
// model whose route carries a warning that needs an answer is refused, since nobody answers during a run.
func (s *service) hold(ctx context.Context, id string, request *agentv1.RunRequest) error {
	if request.GetProvider() != "" || request.GetModel() != "" {
		if _, err := s.agent.SetModel(pickedBy(ctx, "", true), id, request.GetProvider(), request.GetModel(), false); err != nil {
			return refusal(err)
		}
	}
	if request.GetEffort() != "" {
		if _, err := s.agent.SetEffort(ctx, id, request.GetEffort(), false); err != nil {
			return refusal(err)
		}
	}
	return nil
}

// solo follows the message a run sent, from the start of its turn to the end of the work it started, and keeps what decides how the
// run ended.
type solo struct {
	s *service
	r *run
	// deliver hands one event to the stream in the caller's language, and quiet hands none.
	deliver func(*agentv1.WatchResponse) error
	quiet   bool
	profile string
	// made marks a session the run made, which it leaves when it ends, and left that it did.
	made, left bool
	// What the session used before the message, which the run's usage is counted from.
	before baseline
	// Watcher the run's events arrive on.
	events chan *agentv1.WatchResponse
	behind *backlog
	// Ticket the message's turn reports on, the marks it adds to the watcher when the turn begins and ends, whether the message
	// queued a turn under it, and whether its end was taken.
	turn          *ticket
	begun, ended  *agentv1.WatchResponse
	ticketed      bool
	endSeen       bool
	line, model   string
	session       string
	started       bool
	stopped, cut  bool
	halted, reply string
	// exit, failure and card are how the last turn ended. telling and carded hold a failure until the turn's boundary takes it.
	exit, failure, telling string
	card, carded           *agentv1.Failure
	// waiting names what the run waits for when it ended waiting for input.
	waiting string
}

// watch registers the run's watcher on its run before the message is sent, so no event of the message's turn is missed.
func (o *solo) watch() {
	o.events, o.behind = make(chan *agentv1.WatchResponse), newBacklog()
	o.r.mu.Lock()
	o.r.watchers[o.events] = o.behind
	o.r.mu.Unlock()
}

// unwatch removes the run's watcher.
func (o *solo) unwatch() {
	if o.events == nil {
		return
	}
	o.r.mu.Lock()
	delete(o.r.watchers, o.events)
	o.r.mu.Unlock()
}

// ticket makes the ticket the message's turn reports on. The marks reach the run's watcher only from the run that holds the ticket: a
// message that moved to the session's next run is followed by the ticket's channels instead (follow).
func (o *solo) ticket(r *run) {
	o.turn, o.begun, o.ended = newTicket(), &agentv1.WatchResponse{}, &agentv1.WatchResponse{}
	o.turn.opened = func() {
		if o.turn.owner.Load() == r {
			mark(r, o.events, o.begun)
		}
	}
	o.turn.told = func(turnEnd) {
		if o.turn.owner.Load() == r {
			mark(r, o.events, o.ended)
		}
	}
}

// pass hands event to the run's stream unless the run is quiet. A stream that no longer takes events ends the run's context, which the
// run follows.
func (o *solo) pass(event *agentv1.WatchResponse) {
	if o.quiet || o.deliver == nil {
		return
	}
	if err := o.deliver(event); err != nil {
		log.Debug().Str("session", o.r.sessionID()).Err(err).Msg("Could not stream an event of a run")
	}
}

// sent decides what a message that queued no turn of its own came to, from the events its send published: a slash command answered or
// a refusal ends the run with its words, a command that started a reply or queued one, or a message the session took before, is followed
// until the session goes idle, and a message the session took before that already ran ends the run with the reply it got. It reports
// whether the run is over.
func (o *solo) sent(ctx context.Context) bool {
	o.r.mu.Lock()
	events := o.behind.take()
	busy := o.r.busy
	o.r.mu.Unlock()
	var answer *agentv1.WatchResponse
	at, began, queued := -1, -1, false
	for i, event := range events {
		switch e := event.GetEvent().(type) {
		case *agentv1.WatchResponse_Busy:
			if e.Busy && began < 0 {
				began = i
			}
		case *agentv1.WatchResponse_Queue:
			queued = true
		case *agentv1.WatchResponse_Noted:
			if kind := e.Noted.GetKind(); (kind == agentv1.NoticeKind_NOTICE_KIND_ANSWERED || kind == agentv1.NoticeKind_NOTICE_KIND_REFUSED) &&
				e.Noted.GetCommand() == o.line {
				answer, at = event, i
			}
		}
	}
	refused := answer.GetNoted().GetKind() == agentv1.NoticeKind_NOTICE_KIND_REFUSED
	if !refused && (began >= 0 || busy && (queued || answer == nil)) {
		// A reply the send started is followed from the event it began with, after the command's answer when that came first, and one
		// that ran already from the first event.
		o.started = true
		if answer != nil && at < began {
			o.pass(answer)
		}
		for _, event := range events[max(began, 0):] {
			if o.step(event) {
				return true
			}
		}
		return false
	}
	if answer != nil {
		o.pass(answer)
		said := strings.TrimSpace(strings.TrimPrefix(answer.GetNoted().GetText(), answeredText(o.line, "")))
		if refused {
			o.telling = said
		} else {
			o.reply = said
		}
		return true
	}
	o.reply = o.s.agent.lastReply(ctx, o.r.sessionID())
	return true
}

// lastReply returns what the last reply of session id said, from its stored transcript: the text of the newest assistant message after
// the newest user message.
func (a *Agent) lastReply(ctx context.Context, id string) string {
	store, err := a.store()
	if err != nil {
		return ""
	}
	messages, err := store.Messages(ctx, id, sessions.Display)
	if err != nil {
		return ""
	}
	for i := len(messages) - 1; i >= 0; i-- {
		switch role := messages[i].GetRole(); {
		case role == sessionsv1.Role_ROLE_USER:
			return ""
		case role == sessionsv1.Role_ROLE_ASSISTANT && strings.TrimSpace(messages[i].GetText()) != "":
			return strings.TrimSpace(messages[i].GetText())
		}
	}
	return ""
}

// follow takes the run's events until the run is over, which it reports, or until stop closes first. A session released from this
// process while the run follows it is followed by the ticket of the message's turn, or until its run goes idle.
func (o *solo) follow(stop <-chan struct{}) bool {
	a := o.s.agent
	wake, events := o.behind.wake, o.events
	var begins <-chan struct{}
	var ends <-chan turnEnd
	var idle <-chan struct{}
	for {
		select {
		case <-stop:
			return false
		case <-a.ctx.Done():
			return o.shutdown()
		case <-wake:
			if o.taken() {
				return true
			}
		case <-events:
			if o.taken() {
				return true
			}
			events, wake = nil, nil
			if o.ticketed && !o.endSeen {
				ends = o.turn.ended
				if !o.started {
					begins = o.turn.started
				}
			} else {
				idle = o.r.idled()
			}
		case <-begins:
			begins, o.started = nil, true
		case end := <-ends:
			o.turnEnded(end)
			return true
		case <-idle:
			return true
		}
	}
}

// taken takes the events the run's watcher holds and reports whether one of them ended the run.
func (o *solo) taken() bool {
	for _, event := range backlogged(o.r, o.behind) {
		if o.step(event) {
			return true
		}
	}
	return false
}

// step takes one event of the run and reports whether the run is over. Only the events of the run's own turn, and of the work it
// started, reach the stream and decide the run's end: the reply's deltas and messages, notices, the failure, the turn's end, and the
// prompts that leave the run waiting for input.
func (o *solo) step(event *agentv1.WatchResponse) bool {
	switch event {
	case o.begun:
		o.started = true
		return false
	case o.ended:
		return o.turnEnded(<-o.turn.ended)
	}
	switch e := event.GetEvent().(type) {
	case *agentv1.WatchResponse_SnapshotEnd:
		return false
	case *agentv1.WatchResponse_State:
		o.model = cmp.Or(e.State.GetModel(), o.model)
	case *agentv1.WatchResponse_Continued:
		if e.Continued != "" {
			o.session = e.Continued
		}
	}
	if !o.started {
		return false
	}
	o.pass(event)
	switch e := event.GetEvent().(type) {
	case *agentv1.WatchResponse_Busy:
		return !e.Busy
	case *agentv1.WatchResponse_Noted:
		if e.Noted.GetKind() == agentv1.NoticeKind_NOTICE_KIND_FAILED {
			o.telling = e.Noted.GetText()
		}
	case *agentv1.WatchResponse_Stopped:
		o.halt(e.Stopped)
	case *agentv1.WatchResponse_Message:
		if text := strings.TrimSpace(e.Message.GetText()); text != "" && e.Message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
			o.reply = text
		}
	case *agentv1.WatchResponse_Failure:
		o.carded = e.Failure
	case *agentv1.WatchResponse_Turn:
		o.exit, o.failure, o.card = e.Turn.GetExit(), o.telling, o.carded
		o.telling, o.carded = "", nil
	case *agentv1.WatchResponse_Approvals:
		if len(e.Approvals.GetPending()) > 0 {
			o.waiting = waitingApproval
			return true
		}
	case *agentv1.WatchResponse_Questions:
		if len(e.Questions.GetQuestions()) > 0 {
			o.waiting = waitingQuestions
			return true
		}
	}
	return false
}

// turnEnded takes the end of the turn the run's message queued and reports whether the run is over. A message that never ran ends the
// run, and one that joined the reply running when it was queued follows that reply. A turn that finished in a session that waits for
// the background work it started, as a single answer does (lingering), is followed until the session goes idle.
func (o *solo) turnEnded(end turnEnd) bool {
	o.endSeen = true
	o.reply = cmp.Or(o.reply, strings.TrimSpace(end.reply))
	if o.started {
		return o.stopped || end.stopped || !o.lingers()
	}
	switch {
	case end.stopped:
		o.stopped = true
		return true
	case end.err != nil:
		o.telling = end.err.Error()
		return true
	}
	o.started = true
	return false
}

// lingers reports whether the run's session waits for the background work of a finished turn, as a single answer does (client.go).
func (o *solo) lingers() bool {
	o.r.mu.Lock()
	defer o.r.mu.Unlock()
	return o.r.oneshot || o.r.finite.Load() && singleSurface(o.r.surface)
}

// halt takes the stop of a reply. A stop icebath made by stopping itself keeps its words, which say how to resume, and a reply that lost
// its session to another process or stalled failed rather than being stopped.
func (o *solo) halt(stop *agentv1.TurnStopped) {
	switch stop.GetCause() {
	case agentv1.StopCause_STOP_CAUSE_LEASE_LOST:
		o.telling = hooks.StopReason(hooks.StopLeaseLost) + "."
	case agentv1.StopCause_STOP_CAUSE_STALLED:
		o.telling = hooks.StopReason(hooks.StopStalled) + "."
	case agentv1.StopCause_STOP_CAUSE_SHUTDOWN, agentv1.StopCause_STOP_CAUSE_RESTART:
		o.stopped, o.halted = true, stop.GetNotice()
	default:
		o.stopped = true
	}
}

// shutdown ends a run whose server stops: what the run's watcher holds is taken, and a reply the stop cut short says what to do once
// icebath is back.
func (o *solo) shutdown() bool {
	if o.taken() {
		return true
	}
	o.stopped = true
	o.halted = cmp.Or(o.halted, haltedWords(o.s.agent.shutdownCause() == agentv1.StopCause_STOP_CAUSE_RESTART, false, false))
	return true
}

// interrupt stops the run's work once its stream ended before the work did. A message still waiting for its turn is taken out of the
// queue, and a reply that runs is asked to stop and gets launch.signal_grace to wind down, after which the run stops following it.
func (o *solo) interrupt(ctx context.Context) {
	a := o.s.agent
	switch {
	case o.started:
		a.stopRun(o.r, "")
	case o.ticketed:
		a.cancelTicket(o.r, o.turn, hooks.StopRunCancelled)
	}
	o.stopped = true
	grace, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.graceOf(o.r))
	defer cancel()
	if !o.follow(grace.Done()) {
		o.cut = true
	}
}

// graceOf returns how long a reply of r gets to wind down once the stream of its run ended: launch.signal_grace as the session's
// settings have it in use.
func (a *Agent) graceOf(r *run) time.Duration {
	return max(a.settings(r).GetDuration(launchconfig.SignalGrace), 0)
}

// interrupted reports whether the reply was stopped, or cut after its grace.
func (o *solo) interrupted() bool {
	return o.stopped || o.cut
}

// failed reports whether the reply ended with failure words or a failure card.
func (o *solo) failed() bool {
	return o.failure != "" || o.card != nil
}

// unfinished reports whether the reply stopped at its step limit or time budget, or was cut short.
func (o *solo) unfinished() bool {
	return o.exit == agentfailure.ExitBudget || strings.HasPrefix(o.exit, agentfailure.ExitSteps) || o.partial()
}

// partial reports whether the reply was cut short: its output hit the output limit, or its stream dropped while it wrote an action.
func (o *solo) partial() bool {
	return strings.HasPrefix(o.exit, agentfailure.ExitTruncated) || strings.HasPrefix(o.exit, agentfailure.ExitCallDropped)
}

// completed reports whether the reply said something without failing, being stopped or hitting a limit.
func (o *solo) completed() bool {
	return o.reply != "" && !o.failed() && !o.interrupted() && !o.unfinished()
}

// outcome returns how the run ended.
func (o *solo) outcome() agentv1.RunVerdict {
	switch {
	case o.waiting != "":
		return agentv1.RunVerdict_RUN_VERDICT_WAITING_FOR_INPUT
	case o.interrupted():
		return agentv1.RunVerdict_RUN_VERDICT_INTERRUPTED
	case o.failed():
		return agentv1.RunVerdict_RUN_VERDICT_FAILED
	case o.partial():
		return agentv1.RunVerdict_RUN_VERDICT_PARTIAL
	case o.unfinished():
		return agentv1.RunVerdict_RUN_VERDICT_UNFINISHED
	case o.completed():
		return agentv1.RunVerdict_RUN_VERDICT_COMPLETED
	}
	return agentv1.RunVerdict_RUN_VERDICT_EMPTY
}

// why returns the words that say why the reply failed, from its failure notice, else from its failure card.
func (o *solo) why() string {
	if o.failure != "" || o.card == nil {
		return o.failure
	}
	return cmp.Or(strings.TrimSpace(o.card.GetMessage()), agentfailure.Told(o.exit, o.card.GetCode(), o.card.GetProviderTitle(), o.model))
}

// verdict returns the failure code and whether sending the message again may succeed, from the turn's exit, else from its failure card.
// It reports false when neither names one.
func (o *solo) verdict() (string, bool, bool) {
	if exit, ok := agentfailure.Verdict(o.exit); ok {
		return exit.Code, exit.Retryable, true
	}
	if o.card != nil {
		return o.card.GetCode(), o.card.GetRetryable(), true
	}
	return "", false, false
}

// exitWords returns why the turn ended: its boundary's exit, or what the run saw when no boundary said.
func (o *solo) exitWords() string {
	switch {
	case o.exit != "":
		return o.exit
	case o.waiting != "":
		return ""
	case o.interrupted():
		return "interrupted"
	case o.failed():
		return "error"
	case o.reply == "":
		return "empty_response"
	}
	return "completed"
}

// result returns how the run ended, with what it used and the route the session answers with.
func (o *solo) result(ctx context.Context, began time.Time) *agentv1.RunResult {
	a := o.s.agent
	// A failure no turn boundary took is the failure of a turn that never reached one.
	if o.telling != "" || o.carded != nil {
		o.failure, o.card, o.exit = o.telling, o.carded, ""
		o.telling, o.carded = "", nil
	}
	o.session = cmp.Or(o.r.sessionID(), o.session)
	out := &agentv1.RunResult{SessionId: o.session, Verdict: o.outcome(), Reply: o.reply, Exit: o.exitWords(),
		DurationMs: time.Since(began).Milliseconds(), WaitingOn: o.waiting, Halted: o.halted}
	if o.failed() {
		out.Failure = o.why()
	}
	if code, retryable, ok := o.verdict(); ok {
		out.FailureCode, out.Retryable = code, retryable
	}
	out.Usage, out.Helpers, out.HelpersTotal = a.spentSince(ctx, o.before, o.session)
	if chat, err := a.Chat(ctx, o.session, o.profile); err == nil {
		out.Tier, out.Provider, out.Model = chat.GetTier(), chat.GetProvider(), chat.GetModel()
	}
	return out
}

// leave leaves a session the run made, as Leave leaves one, once the run is over and waits for nothing, and returns what the session's
// end hooks said. A session the run did not make is left as it was.
func (o *solo) leave(ctx context.Context, id string) []string {
	if !o.made || o.left || o.waiting != "" {
		return nil
	}
	o.left = true
	// The run made the session, so it may end it: leftBy still keeps it open for a client that watches it or a process that holds it.
	_, _, messages, err := o.s.agent.leftBy(ctx, id, EndClientClose)
	if err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Could not leave the session a run made")
	}
	return messages
}

// abandon is leave for a run that returns before its result, with id the session it made: what the session's end hooks said goes to the
// log, since no result carries it.
func (o *solo) abandon(ctx context.Context, id string) {
	if o.r != nil {
		id = o.r.sessionID()
	}
	unheard(id, o.leave(context.WithoutCancel(ctx), id))
}

// baseline is what the session a run begins in had used before the run sent to it: the main loop's usage and each helper task's.
type baseline struct {
	session string
	usage   *sessionsv1.Usage
	helpers map[string]*sessionsv1.Usage
}

// baselineOf reads what session id has used so far.
func (a *Agent) baselineOf(ctx context.Context, id string) baseline {
	b := baseline{session: id}
	store, err := a.store()
	if err != nil {
		return b
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return b
	}
	b.usage, b.helpers = session.GetUsage(), session.GetHelpers()
	return b
}

// chainOf returns the sessions from session back through the context compactions that continued it to the session b began in, newest
// first. A chain it cannot follow back to that session, or one longer than chainLimit, gives session alone.
func (b baseline) chainOf(ctx context.Context, store sessions.Store, session *sessionsv1.Session) []*sessionsv1.Session {
	chain := []*sessionsv1.Session{session}
	for current := session; current.GetId() != b.session; {
		if current.GetRelation() != sessions.RelationContinuation || current.GetParentId() == "" || len(chain) >= chainLimit {
			return chain[:1]
		}
		parent, err := store.Get(ctx, current.GetParentId())
		if err != nil {
			return chain[:1]
		}
		current = parent
		chain = append(chain, current)
	}
	return chain
}

// whole sums what the main loop used across chain, without what the session the run began in had used before it.
func (b baseline) whole(chain []*sessionsv1.Session) *sessionsv1.Usage {
	parts := make([]*sessionsv1.Usage, len(chain))
	for i, segment := range chain {
		parts[i] = segment.GetUsage()
		if segment.GetId() == b.session && b.usage != nil {
			parts[i] = agentusage.Since(segment.GetUsage(), b.usage)
		}
	}
	return agentusage.Sum(parts[0], parts[1:]...)
}

// split returns what the run used across chain: the main loop's model calls, the helper tasks it started by task, and their sum.
func (b baseline) split(chain []*sessionsv1.Session) (*sessionsv1.Usage, map[string]*sessionsv1.Usage, *sessionsv1.Usage) {
	helped := map[string]*sessionsv1.Usage{}
	for _, segment := range chain {
		for task, now := range segment.GetHelpers() {
			var before *sessionsv1.Usage
			if segment.GetId() == b.session {
				before = b.helpers[task]
			}
			if so, ok := helped[task]; ok {
				helped[task] = agentusage.Sum(so, agentusage.Since(now, before))
			} else {
				helped[task] = agentusage.Since(now, before)
			}
		}
	}
	return agentusage.Split(b.whole(chain), helped)
}

// spentSince returns what a run that began at b used by the time it ended in session last: the main loop's model calls across every
// session it continued into, the helper tasks it started by task, and their sum.
func (a *Agent) spentSince(ctx context.Context, b baseline, last string) (*sessionsv1.Usage, map[string]*sessionsv1.Usage, *sessionsv1.Usage) {
	store, err := a.store()
	if err != nil {
		return agentusage.Split(nil, nil)
	}
	session, err := store.Get(ctx, last)
	if err != nil {
		session = nil
	}
	return b.split(b.chainOf(ctx, store, session))
}

// runSpent puts in reply what a runner job that began at b used, counted as Run counts it, and the service tier its session runs on in
// profile, the session's profile.
func (a *Agent) runSpent(ctx context.Context, b baseline, profile string, reply *runs.Reply) {
	last := cmp.Or(reply.Session, b.session)
	own, byTask, aux := a.spentSince(ctx, b, last)
	reply.Used, reply.HelpersTotal = usageOf(own), usageOf(aux)
	if len(byTask) > 0 {
		reply.Helpers = make(map[string]runs.Usage, len(byTask))
		for task, used := range byTask {
			reply.Helpers[task] = usageOf(used)
		}
	}
	if chat, err := a.Chat(ctx, last, profile); err == nil {
		reply.Tier = chat.GetTier()
	}
}

// usageOf returns the counters of used as the runner keeps them.
func usageOf(used *sessionsv1.Usage) runs.Usage {
	return runs.Usage{Input: used.GetInput(), Output: used.GetOutput(), CacheRead: used.GetCacheRead(), CacheWrite: used.GetCacheWrite(),
		Reasoning: used.GetReasoning(), Calls: used.GetApiCalls(), Cost: used.GetEstimatedCost(), CostStatus: used.GetCostStatus(),
		CostSource: used.GetCostSource()}
}

// overridesOf returns the session overrides a runner job carries as a client's send carries them, or nil when it carries none.
func overridesOf(launch runs.Launch) *agentv1.Overrides {
	out := &agentv1.Overrides{Skills: launch.Skills, RunBudget: launch.RunBudget, PassSessionId: launch.PassSessionID,
		IgnoreRules: launch.IgnoreRules, IgnoreUserConfig: launch.IgnoreUserConfig, SafeMode: launch.SafeMode, Checkpoints: launch.Checkpoints}
	if launch.MaxTurns != nil {
		out.MaxTurns = new(int32(*launch.MaxTurns))
	}
	if len(out.GetSkills()) == 0 && out.MaxTurns == nil && out.RunBudget == nil && out.PassSessionId == nil && out.IgnoreRules == nil &&
		out.IgnoreUserConfig == nil && out.SafeMode == nil && out.Checkpoints == nil {
		return nil
	}
	return out
}
