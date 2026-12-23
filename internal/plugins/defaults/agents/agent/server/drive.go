package server

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Driver adapts Agent to runner.Driver for automated sessions and /bg tasks without exposing Close.
type Driver struct {
	Agent *Agent
	// Linger is how long the run of a command that answered without starting a reply is followed before it ends, so a reply the
	// command set off a moment later is still followed. Zero is quietly, two seconds.
	Linger time.Duration
}

// Drives returns a Driver bound to a and registers host as its runner.
func (a *Agent) Drives(host *runs.Runner) Driver {
	a.runner = host
	return Driver{Agent: a}
}

// Finalize implements runner.Finalizer for a chat app service that stops with the process: it ends sessions for good, firing each
// one's on_session_finalize hooks once, and returns the messages the hooks gave per session so each reaches its own chat.
func (d Driver) Finalize(ctx context.Context, sessions []string, reason string) map[string][]string {
	return d.Agent.endAll(ctx, sessions, reason)
}

// Halting implements runner.Halter: as icebath begins to stop, every turn an integration started stops waiting for its session's
// background work, so the stop never waits on it and the turn supersedes that work like any other (forks.go awaitForks).
func (d Driver) Halting(context.Context, []runs.Record) {
	a := d.Agent
	a.stopping.Store(true)
	for _, r := range a.held() {
		r.mu.Lock()
		r.endWait()
		r.mu.Unlock()
	}
}

func (Driver) Sources() []runs.Source {
	return []runs.Source{{Name: backgroundSource, Title: "Background"}}
}

// Timeouts for gracefully stopping an active run and waiting for a quiet command.
const (
	stopGrace = 30 * time.Second
	quietly   = 2 * time.Second
)

// Drive submits job.Text to its session (creating one if needed) and waits for the reply, failure, or cancellation.
func (d Driver) Drive(ctx context.Context, job *runs.Run) (runs.Reply, error) {
	a := d.Agent
	id := job.Session
	made := id == ""
	if made {
		var err error
		if id, err = d.made(ctx, job); err != nil {
			return runs.Reply{}, err
		}
	} else if store, err := a.store(); err != nil {
		return runs.Reply{}, err
	} else if session, err := store.Get(ctx, id); err != nil {
		return runs.Reply{}, err
	} else if job.Profile != "" && session.GetProfile() != job.Profile {
		// Reject runs targeting a session in another profile.
		return runs.Reply{}, sessions.ErrNotFound
	}
	job.In(id)
	reply := runs.Reply{Session: id}
	r, err := a.run(id)
	if err != nil {
		return reply, err
	}
	// A session started or forked from another session inherits the window holder of that parent or source session, so the window
	// that holds the parent holds it too from the start.
	if made {
		parent := a.here(job.Parent)
		if parent == nil && job.From != "" {
			parent = a.here(job.From)
		}
		if parent != nil && parent != r {
			holder := parent.heldBy()
			r.mu.Lock()
			r.holder = holder
			r.mu.Unlock()
			a.stir()
		}
	}
	// Keep background work scoped within finite runs.
	if job.Finite {
		r.finite.Store(true)
	}
	// A client's session overrides and its yolo apply as they apply to a message a client sends (launch.go).
	if err := a.launched(ctx, id, overridesOf(job.Launch)); err != nil {
		return reply, err
	}
	if job.Yolo {
		if _, err := a.approvals.Skip(a.settings(r), id, true); err != nil {
			return reply, err
		}
	}
	// Apply run overrides only for the current turn on existing sessions.
	var asked *wants
	if !made {
		if asked, err = d.wants(ctx, r, job); err != nil {
			return reply, err
		}
	}
	if made {
		// A run that names the mixture provider runs its new session through that preset instead of one model.
		if job.Provider == api.MixtureProvider {
			if _, err := a.SetMixture(ctx, id, job.Model, false); err != nil {
				return reply, err
			}
		} else if job.Model != "" || job.Provider != "" {
			if _, err := a.SetModel(runPick(ctx, job.Unattended), id, job.Provider, job.Model, false); err != nil {
				return reply, err
			}
		}
		if job.Effort != "" {
			if _, err := a.SetEffort(ctx, id, job.Effort, false); err != nil {
				return reply, err
			}
		}
		if job.Speed != "" {
			if _, err := a.SetSpeed(ctx, id, job.Speed, false); err != nil {
				return reply, err
			}
		}
	}
	// What the session used before the run is what the run's usage is counted from (single.go).
	before := a.baselineOf(ctx, id)
	// Subscribe via a backlog so the runner never drops events and observes session continuations.
	events, behind := make(chan *agentv1.WatchResponse), newBacklog()
	r.mu.Lock()
	r.watchers[events] = behind
	busy := r.busy
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.watchers, events)
		r.mu.Unlock()
	}()
	// Set the execution kind (cron, kanban, or compute) for this run.
	kind := workers.Kind(job.Worker)
	text := strings.TrimSpace(job.Text)
	word, _, _ := slash.Split(text)
	// The turn is attributed to the sanitized run author.
	author, _ := tools.CleanAuthor(job.Author.ID, job.Author.Name, job.Author.Bot, job.Author.Hops, "")
	if command, _, ok := a.slash.Command(a.settingsWith(r, asked), text); ok && named().MatchString(word) {
		// Existing sessions with per-run overrides only allow skill commands, because other commands mutate session state.
		if asked != nil && !command.Skill {
			return reply, fmt.Errorf("The run specifies overrides for an existing session, so it may only send skill commands (/%s is not a "+
				"skill command). Send a regular message instead, or let the run create its own session.", command.Name)
		}
		// Run command-triggered turns under the run's worker kind.
		r.mu.Lock()
		r.worker = kind
		r.mu.Unlock()
		defer func() {
			r.mu.Lock()
			if r.worker == kind {
				r.worker = ""
			}
			r.mu.Unlock()
		}()
		scheduled := writing{text: text, byline: byline{author: author}}
		// Unattended commands (loops, heartbeats, jobs, or relayed messages) run under the requester's restricted permissions
		// via absent, anchored to job.Asked when originating from another session (such as batch rows or /bg tasks).
		if author != (tools.Author{}) {
			a.absent(ctx, r, cmp.Or(job.Asked, id), job.Source, author, &scheduled)
		}
		// Forward run overrides and author metadata into skill commands.
		if err := a.wrote(quieting(tools.WithAuthor(unwatching(wanting(ctx, asked), job), author), job.Quiet), id, scheduled); err != nil {
			return reply, err
		}
		reply = d.follow(ctx, job, r, events, behind, busy, reply)
	} else {
		// The message is queued behind pending user input and delimited with ticket marker events.
		t := newTicket()
		t.worker = kind
		begun, ended := &agentv1.WatchResponse{}, &agentv1.WatchResponse{}
		// The marks go to this run's watcher only under this run's lock. A ticket that moved to the session's next run reports through
		// its channels instead (await).
		t.opened = func() {
			if t.owner.Load() == r {
				mark(r, events, begun)
			}
		}
		t.told = func(turnEnd) {
			if t.owner.Load() == r {
				mark(r, events, ended)
			}
		}
		turnStarted := ""
		if job.Source == "kanban" {
			turnStarted = approvals.StartedWake
		}
		// This admits the message with the run's principal, request ID, and room member guard.
		if err := a.submit(unwatching(ctx, job), id, queued{text: text, display: job.Display, media: job.Media, scope: job.Scope, auto: true,
			ticket: t, wants: asked, principal: job.Principal, request: job.RequestID, hosted: job.Hosted, started: turnStarted,
			byline: byline{author: author}, quiet: job.Quiet}); err != nil {
			return reply, err
		}
		reply = d.await(ctx, job, r, events, behind, t, begun, ended, reply)
	}
	a.runSpent(context.WithoutCancel(ctx), before, r.profileName(), &reply)
	if made && (job.Unattended || reply.Stopped) {
		d.release(reply.Session)
	}
	return reply, nil
}

// unplaced is the fallback platform name used when no chat app vouches for an unattended command sender.
const unplaced = "unattended"

// absent restricts commands sent on behalf of an unattended sender (scheduled chat tasks, relayed bots, or proxied clients).
// Such commands answer no prompt (standing.absent), cannot relax protections (heldBack, tools.GuardOf), lack admin rights, and are
// limited to what the sender may run in session chat. The chat app or the bots relay that vouches for the sender says why it may not
// relax one when it knows (runner.Allowance.Guarded), and scheduledGuard says it otherwise. If no chat app vouches for the sender, only
// profile skill commands are allowed under a non-local surface.
func (a *Agent) absent(ctx context.Context, r *run, chat, source string, author tools.Author, message *writing) {
	message.stand = standing{chat: true, absent: true, guarded: scheduledGuard}
	message.derived = true
	cfg := a.config.In(r.profileName())
	if a.runner != nil {
		if allowed, fronts := a.runner.Allows(ctx, cfg, chat, author); fronts {
			message.commands, message.app = allowed.Commands, judgedFrom(allowed.Platform, source)
			message.stand.guarded = cmp.Or(allowed.Guarded, scheduledGuard)
			return
		}
	}
	names := []string{}
	for _, command := range a.slash.Commands(cfg) {
		if command.Skill {
			names = append(names, strings.ToLower(command.Name))
		}
	}
	message.commands, message.app = names, judgedFrom(source)
}

// judgedFrom returns the first non-local surface lowercased, or unplaced if all inputs are local or empty.
func judgedFrom(surfaces ...string) string {
	for _, surface := range surfaces {
		if surface = strings.ToLower(strings.TrimSpace(surface)); !tools.Local(surface) {
			return surface
		}
	}
	return unplaced
}

// wants stores per-turn overrides (settings, tools, max turns, model, effort, and skills) on an existing session.
type wants struct {
	settings map[string]any
	skills   []string
	// Stores the session's prior failover state while a turn overrides its model or provider.
	routed bool
	prior  *failover
}

// wants builds per-turn overrides from job, or nil if no overrides are specified.
func (d Driver) wants(ctx context.Context, r *run, job *runs.Run) (*wants, error) {
	a := d.Agent
	values := maps.Clone(job.Settings)
	if values == nil {
		values = map[string]any{}
	}
	if job.Steps > 0 {
		values[agentconfig.MaxTurns] = job.Steps
	}
	if told := strings.TrimSpace(job.Instructions); told != "" {
		values[agentconfig.ChatInstructions] = told
	}
	if prefill := strings.TrimSpace(job.Prefill); prefill != "" {
		values[agentconfig.PrefillMessagesFile] = prefill
	}
	// Disable fallbacks when the run is pinned to a specific model.
	if job.Pinned {
		values[agentconfig.Fallbacks] = []string{}
	}
	if job.Provider == api.MixtureProvider {
		// The mixture provider names a preset, not a model: this turn alone runs through it.
		preset, err := mixturePick(a.settings(r), job.Model)
		if err != nil {
			return nil, err
		}
		values[agentconfig.MixtureActive] = preset
	} else if job.Model != "" || job.Provider != "" {
		model, _, err := a.modelValues(ctx, r, job.Provider, job.Model)
		if err != nil {
			return nil, err
		}
		if _, err := a.vetPick(runPick(ctx, job.Unattended), r, model); err != nil {
			return nil, err
		}
		maps.Copy(values, model)
	}
	if job.Effort != "" {
		effort, err := effortValue(job.Effort)
		if err != nil {
			return nil, err
		}
		values[agentconfig.ReasoningEffort] = effort
	}
	if job.Speed != "" {
		speed, err := speedValue(job.Speed)
		if err != nil {
			return nil, err
		}
		values[agentconfig.ServiceTier] = speed
	}
	skills := skillNames(job.Skills)
	if len(values) == 0 && len(skills) == 0 {
		return nil, nil
	}
	_, model := values[agentconfig.Model]
	_, provider := values[agentconfig.Provider]
	return &wants{settings: values, skills: skills, routed: model || provider}, nil
}

// wantsKey stores *wants in a context.
type wantsKey struct{}

// wanting attaches w to ctx, or returns ctx unchanged if w is nil.
func wanting(ctx context.Context, w *wants) context.Context {
	if w == nil {
		return ctx
	}
	return context.WithValue(ctx, wantsKey{}, w)
}

// wantsOf returns the *wants attached to ctx, or nil.
func wantsOf(ctx context.Context) *wants {
	w, _ := ctx.Value(wantsKey{}).(*wants)
	return w
}

// quietKey marks a context whose queued turn is a quiet wakeup.
type quietKey struct{}

// quieting marks ctx so the turn it queues is a quiet wakeup, or returns ctx unchanged when quiet is false.
func quieting(ctx context.Context, quiet bool) context.Context {
	if !quiet {
		return ctx
	}
	return context.WithValue(ctx, quietKey{}, true)
}

// quietOf reports whether ctx asks for a quiet wakeup.
func quietOf(ctx context.Context) bool {
	quiet, _ := ctx.Value(quietKey{}).(bool)
	return quiet
}

// want applies w for the upcoming turn, temporarily swapping out the session's failover state if routed.
func (a *Agent) want(r *run, w *wants) {
	bound := *w
	r.mu.Lock()
	if bound.routed {
		bound.prior = r.failover
		r.failover = r.failover.fresh()
	}
	r.wants = &bound
	r.mu.Unlock()
	a.changed(r)
}

// unwant clears per-turn overrides and restores prior failover state, keeping learned reasoning refusals.
func (a *Agent) unwant(r *run) {
	r.mu.Lock()
	w := r.wants
	r.mu.Unlock()
	if w == nil {
		return
	}
	r.mu.Lock()
	r.wants = nil
	if w.routed {
		r.failover = w.prior
	}
	r.mu.Unlock()
	a.changed(r)
}

// made creates a new session for job, copying forked history if From is set and applying job settings and skills.
func (d Driver) made(ctx context.Context, job *runs.Run) (string, error) {
	a := d.Agent
	store, err := a.store()
	if err != nil {
		return "", err
	}
	dir := job.Directory
	var from *sessionsv1.Session
	if job.From != "" {
		if from, err = store.Get(ctx, job.From); err != nil {
			return "", err
		}
		dir = cmp.Or(dir, from.GetDirectory())
	}
	if dir == "" {
		if dir, err = a.sessions.Folder(a.config.In(job.Profile)); err != nil {
			return "", err
		}
	}
	title := ""
	if job.Title != "" {
		if title, err = store.NextTitle(ctx, job.Profile, sessions.FitTitle(job.Title)); err != nil {
			return "", err
		}
	}
	// Sessions created from another's messages are forks, while sessions started by a parent are spawned.
	made := &sessionsv1.Session{Profile: job.Profile, Source: job.Source, Directory: dir, Title: title, Hidden: job.Hidden}
	switch {
	case from != nil:
		made.ParentId, made.Relation = from.GetId(), sessions.RelationFork
	case job.Parent != "":
		made.ParentId, made.Relation = job.Parent, sessions.RelationSpawned
	}
	var copied []*sessionsv1.Message
	if from != nil {
		if copied, err = forked(ctx, store, from.GetId(), job.FromLimit); err != nil {
			return "", err
		}
	}
	session, err := store.Create(ctx, made, copied...)
	if err != nil {
		return "", err
	}
	values := maps.Clone(job.Settings)
	if values == nil {
		values = map[string]any{}
	}
	if job.Steps > 0 {
		values[agentconfig.MaxTurns] = job.Steps
	}
	if told := strings.TrimSpace(job.Instructions); told != "" {
		values[agentconfig.ChatInstructions] = told
	}
	if prefill := strings.TrimSpace(job.Prefill); prefill != "" {
		values[agentconfig.PrefillMessagesFile] = prefill
	}
	// Disable fallbacks when the run is pinned to a specific model.
	if job.Pinned {
		values[agentconfig.Fallbacks] = []string{}
	}
	if len(values) > 0 {
		if _, err := store.Configure(ctx, session.GetId(), values, nil, false); err != nil {
			return "", err
		}
	}
	if skills := skillNames(job.Skills); len(skills) > 0 {
		if err := store.Update(ctx, session.GetId(), sessions.Change{ModelConfig: map[string]any{skillsKey: skills}}); err != nil {
			return "", err
		}
	}
	return session.GetId(), nil
}

// forked clones non-removed messages from from, bounded to limit runes starting at a user message.
func forked(ctx context.Context, store sessions.Store, from string, limit int) ([]*sessionsv1.Message, error) {
	history, err := store.Messages(ctx, from, sessions.Model)
	if err != nil {
		return nil, err
	}
	copied := make([]*sessionsv1.Message, 0, len(history))
	for _, message := range history {
		if message.GetRemoved() {
			continue
		}
		clone := proto.Clone(message).(*sessionsv1.Message)
		clone.Id, clone.Uid, clone.Time = 0, "", nil
		copied = append(copied, clone)
	}
	if limit > 0 {
		start, used := len(copied), 0
		for i := len(copied) - 1; i >= 0; i-- {
			if used += carried(copied[i]); used > limit {
				break
			}
			if copied[i].GetRole() == sessionsv1.Role_ROLE_USER {
				start = i
			}
		}
		copied = copied[start:]
	}
	return copied, nil
}

// carried returns the rune count of message text and tool call arguments.
func carried(message *sessionsv1.Message) int {
	n := len([]rune(message.GetText()))
	for _, call := range message.GetToolCalls() {
		n += len([]rune(call.GetArguments()))
	}
	return n
}

// backlogged returns the events waiting in the run's backlog for a run that follows the session, oldest first, and empties it.
func backlogged(r *run, behind *backlog) []*agentv1.WatchResponse {
	r.mu.Lock()
	defer r.mu.Unlock()
	return behind.take()
}

// follow monitors session events until the command-started reply finishes or the session is released.
func (d Driver) follow(ctx context.Context, job *runs.Run, r *run, events chan *agentv1.WatchResponse, behind *backlog, busy bool,
	reply runs.Reply) runs.Reply {
	a := d.Agent
	started := busy
	// This ignores an already-running turn and tracks only the reply started by this command.
	telling := false
	// Commands that do not start a turn return their output in the notice that answers the command line.
	line, _, _ := strings.Cut(strings.TrimSpace(job.Text), "\n")
	answered := answeredText(line, "")
	stopping := ctx.Done()
	var deadline <-chan time.Time
	// A command without a reply is done once idle with an empty backlog after the quiet delay.
	quiet, lapsed := time.After(cmp.Or(d.Linger, quietly)), false
	over := func() bool {
		r.mu.Lock()
		waiting := len(behind.events) > 0
		r.mu.Unlock()
		return lapsed && !started && !waiting && d.Idle(reply.Session)
	}
	// Failure card emitted before the turn event so exit verdicts can override it.
	var card *agentv1.Failure
	// step processes one event and returns true if the tracked reply finished.
	step := func(event *agentv1.WatchResponse) bool {
		job.Touch()
		if telling {
			told(job, r, event)
		}
		switch e := event.GetEvent().(type) {
		case *agentv1.WatchResponse_Busy:
			if e.Busy {
				started, telling = true, true
			} else if started {
				return true
			}
		case *agentv1.WatchResponse_Stopped:
			reply.Stopped = true
		case *agentv1.WatchResponse_Noted:
			switch kind, text := e.Noted.GetKind(), e.Noted.GetText(); {
			case kind == agentv1.NoticeKind_NOTICE_KIND_FAILED:
				reply.Failure = text
			case !started && e.Noted.GetCommand() == line && strings.HasPrefix(text, answered):
				reply.Text = strings.TrimSpace(strings.TrimPrefix(text, answered))
				// A refused command starts no reply, so the run is over as soon as its refusal arrives, without the quiet delay.
				if kind == agentv1.NoticeKind_NOTICE_KIND_REFUSED {
					return true
				}
			}
		case *agentv1.WatchResponse_Message:
			if started && e.Message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && strings.TrimSpace(e.Message.GetText()) != "" {
				reply.Text = strings.TrimSpace(e.Message.GetText())
			}
		case *agentv1.WatchResponse_Continued:
			if e.Continued != "" {
				reply.Session = e.Continued
				job.In(e.Continued)
			}
		case *agentv1.WatchResponse_Failure:
			// The failure card is stored before the turn event overrides it.
			if started {
				card = e.Failure
				reply.Reason, reply.Retryable = e.Failure.GetCode(), e.Failure.GetRetryable()
			}
		case *agentv1.WatchResponse_Turn:
			if started {
				exit := e.Turn.GetExit()
				reply.Turn, reply.Row = e.Turn.GetTurnId(), e.Turn.GetUserRow()
				verdict, named := agentfailure.ExitOf(exit)
				// The exit verdict overrides the earlier failure card.
				if stands, ok := agentfailure.Verdict(exit); ok {
					reply.Reason, reply.Retryable = stands.Code, stands.Retryable
				}
				r.mu.Lock()
				asked, model, steps, models := r.asked, r.model, r.steps, r.explainers()
				r.mu.Unlock()
				reply.Explained = !reply.Stopped && explainedBy(reply.Text, exit, models...)
				// Populate failure text from the exit reason if the turn omitted a failure message.
				if named && verdict.Fails && reply.Failure == "" {
					reply.Failure = agentfailure.Told(exit, card.GetCode(), card.GetProviderTitle(), cmp.Or(asked, model))
				}
				// Record budget exhaustion and step limit when the turn hits its cap.
				if reply.Exhausted = exit == agentfailure.ExitBudget || strings.HasPrefix(exit, agentfailure.ExitSteps); reply.Exhausted {
					reply.Budget = steps
				}
				card = nil
			}
		case *agentv1.WatchResponse_Approvals:
			if started && job.Unattended && len(e.Approvals.GetPending()) > 0 {
				reply.Waiting = true
				reply.Failure = cmp.Or(reply.Failure, "The agent requested an approval in an unattended run.")
				a.Stop(reply.Session)
			}
		case *agentv1.WatchResponse_Questions:
			if started && job.Unattended && len(e.Questions.GetQuestions()) > 0 {
				reply.Waiting = true
				reply.Failure = cmp.Or(reply.Failure, "The agent asked a question in an unattended run.")
				a.Stop(reply.Session)
			}
		}
		return false
	}
	for {
		select {
		case <-stopping:
			stopping = nil
			a.Stop(reply.Session)
			reply.Stopped = true
			deadline = time.After(stopGrace)
		case <-deadline:
			return reply
		case <-quiet:
			quiet, lapsed = nil, true
			if over() {
				return reply
			}
		case <-a.ctx.Done():
			reply.Stopped, reply.Failure = true, "icebath stopped before the reply ended."
			return reply
		case <-behind.wake:
			for _, event := range backlogged(r, behind) {
				if step(event) {
					return reply
				}
			}
			if over() {
				return reply
			}
		case <-events:
			// Session released: drain remaining backlog events and wait for idle in the store.
			for _, event := range backlogged(r, behind) {
				if step(event) {
					return reply
				}
			}
			return d.settled(ctx, r, reply)
		}
	}
}

// explainedBy reports whether text matches the generated failure explanation for exit and any model.
func explainedBy(text, exit string, models ...string) bool {
	if text = strings.TrimSpace(text); text == "" {
		return false
	}
	for _, cause := range fault.Causes() {
		for _, model := range append(models, "") {
			if words := strings.TrimSpace(agentfailure.Explain(exit, cause, model)); words != "" && words == text {
				return true
			}
		}
	}
	return false
}

// ticket tracks lifecycle and cancellation for a single queued turn.
type ticket struct {
	started chan struct{}
	ended   chan turnEnd
	// Cancels the running turn, or nil before start and after completion (requires r.mu).
	stop context.CancelFunc
	// Lifecycle callbacks invoked once when the turn starts and finishes, under the lock of the run that holds the ticket.
	opened func()
	told   func(turnEnd)
	// Run whose queue or turn holds the ticket, set under that run's lock when its message is queued there. A message queued after an
	// idle close moves to the session's next run and takes its ticket along, so the callbacks and a cancellation read it to learn
	// whose lock guards the ticket.
	owner atomic.Pointer[run]
	// Worker execution kind requested by the run, defaulting to compute when empty.
	worker workers.Kind
}

// turnEnd summarizes outcome, reply text, errors, and metadata for a completed turn.
type turnEnd struct {
	reply   string
	err     error
	stopped bool
	// Hook stop cause if stopped externally.
	halted string
	// Provider failure cause, provider name, and reset timestamp if rate-limited.
	cause    string
	provider string
	resets   time.Time
	// True if the turn hit its model call budget.
	exhausted bool
	// Number of model calls answered during the turn.
	answered int
	// Turn ID and user message row ID (0 if unpersisted).
	turn string
	row  int64
	// Normalized failure reason and retryability flag.
	reason    string
	retryable bool
	// Step limit when the turn hit its budget, or 0 otherwise.
	budget int
	// Exit reason and candidate models for detecting canned failure explanations.
	exit   string
	models []string
	// Tool calls the turn attempted and refused, and the session store fault that failed it (tally.go).
	tally turnTally
}

func newTicket() *ticket {
	return &ticket{started: make(chan struct{}), ended: make(chan turnEnd, 1)}
}

// began marks the ticket as started and invokes opened under r.mu.
func (t *ticket) began(stop context.CancelFunc) {
	t.stop = stop
	close(t.started)
	if t.opened != nil {
		t.opened()
	}
}

// mark appends sign to a watcher's backlog or sends it directly, dropping unresponsive non-backlog watchers under r.mu.
func mark(r *run, events chan *agentv1.WatchResponse, sign *agentv1.WatchResponse) {
	behind, watching := r.watchers[events]
	switch {
	case !watching:
		return
	case behind != nil:
		behind.add(sign)
		return
	}
	select {
	case events <- sign:
	default:
		delete(r.watchers, events)
		close(events)
	}
}

// end delivers the turnEnd result and invokes told under r.mu.
func (t *ticket) end(e turnEnd) {
	if t == nil {
		return
	}
	t.stop = nil
	select {
	case t.ended <- e:
	default:
		return
	}
	if t.told != nil {
		t.told(e)
	}
}

// cancelTicket cancels the running turn for t or removes it from the queue it waits in. r is the run the caller knows the ticket
// by: a ticket whose message moved to another run of the session is cancelled there, under that run's lock.
func (a *Agent) cancelTicket(r *run, t *ticket, cause string) {
	for {
		r.mu.Lock()
		owner := t.owner.Load()
		if owner == nil || owner == r {
			break
		}
		r.mu.Unlock()
		r = owner
	}
	if t.stop != nil {
		if r.halt == "" {
			r.halt = cause
		}
		t.stop()
		r.mu.Unlock()
		return
	}
	admission := ""
	if at := slices.IndexFunc(r.queue, func(q queued) bool { return q.ticket == t }); at >= 0 {
		admission = r.queue[at].admission
		r.queue = slices.Delete(r.queue, at, at+1)
		r.unhold()
		t.end(turnEnd{stopped: true})
	}
	r.mu.Unlock()
	// This withdraws the admission outside r.mu to avoid holding the run lock during store writes.
	a.settleAdmission(r, admission)
}

// await collects events for the run's turn between its start and end marks, handling cancellation and unattended prompts.
func (d Driver) await(ctx context.Context, job *runs.Run, r *run, events chan *agentv1.WatchResponse, behind *backlog, t *ticket,
	begun, ended *agentv1.WatchResponse, reply runs.Reply) runs.Reply {
	a := d.Agent
	running := false
	stopping := ctx.Done()
	var deadline <-chan time.Time
	// Ticket channels used if the session is released mid-turn.
	var started <-chan struct{}
	var over <-chan turnEnd
	wake := behind.wake
	finish := func(end turnEnd) runs.Reply {
		reply.Session = r.sessionID()
		reply.Text = cmp.Or(strings.TrimSpace(end.reply), reply.Text)
		reply.Cause, reply.Exhausted = end.cause, end.exhausted
		reply.Provider, reply.Resets, reply.Answered = end.provider, end.resets, end.answered
		reply.Turn, reply.Row = end.turn, end.row
		reply.Reason, reply.Retryable = end.reason, end.retryable
		reply.Explained = !end.stopped && explainedBy(reply.Text, end.exit, end.models...)
		reply.Budget = end.budget
		reply.Attempted, reply.Refused, reply.RefusedNames, reply.Stored = end.tally.attempted, end.tally.refused, end.tally.names,
			end.tally.stored
		switch {
		case end.stopped:
			reply.Stopped = true
			// Report lease-loss or watchdog-stall stop causes as run failures.
			if end.halted == hooks.StopLeaseLost || end.halted == hooks.StopStalled {
				reply.Failure = cmp.Or(reply.Failure, hooks.StopReason(end.halted)+".")
			}
		case end.err != nil:
			reply.Failure = cmp.Or(reply.Failure, end.err.Error())
		}
		return reply
	}
	// step processes one event and returns true if the turn ended.
	step := func(event *agentv1.WatchResponse) bool {
		job.Touch()
		switch event {
		case begun:
			running = true
			return false
		case ended:
			return true
		}
		if !running {
			return false
		}
		told(job, r, event)
		switch e := event.GetEvent().(type) {
		case *agentv1.WatchResponse_Message:
			if e.Message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && strings.TrimSpace(e.Message.GetText()) != "" {
				reply.Text = strings.TrimSpace(e.Message.GetText())
			}
		case *agentv1.WatchResponse_Continued:
			if e.Continued != "" {
				reply.Session = e.Continued
				job.In(e.Continued)
			}
		case *agentv1.WatchResponse_Approvals:
			if job.Unattended && len(e.Approvals.GetPending()) > 0 {
				reply.Waiting = true
				reply.Failure = cmp.Or(reply.Failure, "The agent requested an approval in an unattended run.")
				a.cancelTicket(r, t, hooks.StopUnattended)
			}
		case *agentv1.WatchResponse_Questions:
			if job.Unattended && len(e.Questions.GetQuestions()) > 0 {
				reply.Waiting = true
				reply.Failure = cmp.Or(reply.Failure, "The agent asked a question in an unattended run.")
				a.cancelTicket(r, t, hooks.StopUnattended)
			}
		}
		return false
	}
	for {
		select {
		case <-stopping:
			stopping = nil
			a.cancelTicket(r, t, hooks.StopRunCancelled)
			reply.Stopped = true
			deadline = time.After(stopGrace)
		case <-deadline:
			return reply
		case <-a.ctx.Done():
			reply.Stopped, reply.Failure = true, "icebath stopped before the reply ended."
			return reply
		case <-started:
			started, running = nil, true
			job.Touch()
		case end := <-over:
			return finish(end)
		case <-wake:
			for _, event := range backlogged(r, behind) {
				if step(event) {
					// Ticket already received turnEnd before the end marker was processed.
					return finish(<-t.ended)
				}
			}
		case <-events:
			// Session released: drain remaining backlog events, then fall back to ticket channels.
			for _, event := range backlogged(r, behind) {
				if step(event) {
					return finish(<-t.ended)
				}
			}
			events, wake, over = nil, nil, t.ended
			if !running {
				started = t.started
			}
		}
	}
}

// told converts a WatchResponse into a runs.Step and invokes job.Watch.
func told(job *runs.Run, r *run, event *agentv1.WatchResponse) {
	if job.Watch == nil {
		return
	}
	var step runs.Step
	switch e := event.GetEvent().(type) {
	case *agentv1.WatchResponse_Delta:
		step = runs.Step{Delta: e.Delta.GetText(), Reasoning: e.Delta.GetReasoning(), Restart: e.Delta.GetRestart()}
		if step.Delta == "" && step.Reasoning == "" && !step.Restart {
			return
		}
	case *agentv1.WatchResponse_Message:
		step = runs.Step{Message: e.Message}
	case *agentv1.WatchResponse_Progress:
		step = runs.Step{Progress: &runs.Progress{Call: e.Progress.GetToolCallId(), Tool: e.Progress.GetName(), Message: e.Progress.GetMessage(),
			Done: e.Progress.GetProgress(), Total: e.Progress.Total}}
	case *agentv1.WatchResponse_Approvals:
		step = runs.Step{Prompted: true}
		for _, p := range e.Approvals.GetPending() {
			approval := runs.Approval{ID: p.GetId(), Command: p.GetCommand(), Reason: p.GetReason(), Title: p.GetTitle(),
				Deadline: p.GetDeadline().AsTime()}
			for _, choice := range p.GetChoices() {
				approval.Choices = append(approval.Choices, runs.Choice{Value: choice.GetValue(), Label: choice.GetLabel()})
			}
			step.Approvals = append(step.Approvals, approval)
		}
	case *agentv1.WatchResponse_Questions:
		step = runs.Step{Asked: true}
		if asked := chatQuestions(e.Questions); asked != nil {
			step.Questions = &runs.Questions{ID: asked.ID, From: asked.From}
			for _, q := range asked.Questions {
				step.Questions.Questions = append(step.Questions.Questions, runs.Question{ID: q.ID, Text: q.Text, Choices: q.Choices, Multi: q.Multi,
					Secret: q.Secret})
			}
		}
	case *agentv1.WatchResponse_Continued:
		if e.Continued == "" {
			return
		}
		step = runs.Step{Continued: e.Continued}
	case *agentv1.WatchResponse_Notice:
		if strings.TrimSpace(e.Notice) == "" {
			return
		}
		step = runs.Step{Notice: e.Notice}
	case *agentv1.WatchResponse_Noted:
		// Skip failure notices already surfaced in Reply.Failure. A stop is its own event, surfaced in Reply.Stopped.
		if strings.TrimSpace(e.Noted.GetText()) == "" || e.Noted.GetKind() == agentv1.NoticeKind_NOTICE_KIND_FAILED {
			return
		}
		step = runs.Step{Notice: e.Noted.GetText()}
	default:
		return
	}
	r.mu.Lock()
	step.DataUse = dataUse(r.uses, step.Message.GetDataUse())
	r.mu.Unlock()
	job.Watch(step)
}

// settled waits for a released run to become idle and reads the final assistant reply from the store.
func (d Driver) settled(ctx context.Context, r *run, reply runs.Reply) runs.Reply {
	for {
		// This uses the run's own context because a released run still finishes its active turn.
		select {
		case <-ctx.Done():
			d.Agent.Stop(r.sessionID())
			reply.Stopped = true
			return reply
		case <-d.Agent.ctx.Done():
			reply.Stopped, reply.Failure = true, "icebath stopped before the reply ended."
			return reply
		case <-r.idled():
		}
		// Wait for any subsequent turn that started before idle, not queued messages.
		r.mu.Lock()
		busy := r.busy
		r.mu.Unlock()
		if !busy {
			break
		}
	}
	reply.Session = r.sessionID()
	store, err := d.Agent.store()
	if err != nil {
		return reply
	}
	messages, err := store.Messages(ctx, reply.Session, sessions.Display)
	if err != nil {
		return reply
	}
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].GetRole() == sessionsv1.Role_ROLE_USER {
			break
		}
		if messages[i].GetRole() == sessionsv1.Role_ROLE_ASSISTANT && strings.TrimSpace(messages[i].GetText()) != "" {
			reply.Text = strings.TrimSpace(messages[i].GetText())
			break
		}
	}
	return reply
}

// release closes a run-created session when it has zero active watchers.
func (d Driver) release(id string) {
	a := d.Agent
	r := a.here(id)
	if r == nil {
		return
	}
	r.mu.Lock()
	watched := 0
	for _, n := range r.life.clients {
		watched += n
	}
	r.mu.Unlock()
	if watched == 0 {
		a.close(r, "")
	}
}

// Idle reports whether session is free of active turns or ready queued work.
func (d Driver) Idle(session string) bool {
	r := d.Agent.here(session)
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.busy && !r.ready()
}

// Quiet returns a closed channel if session is idle, or a channel that closes when the active turn finishes.
func (d Driver) Quiet(session string) <-chan struct{} {
	if r := d.Agent.here(session); r != nil {
		return r.idled()
	}
	done := make(chan struct{})
	close(done)
	return done
}

// Note appends an assistant message to session once idle and publishes it to watchers.
func (d Driver) Note(ctx context.Context, session, text string) error {
	a := d.Agent
	r, err := a.run(session)
	if err != nil {
		return err
	}
	store, err := a.store()
	if err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-r.idled():
		}
		// Hold r.writing across idle check and store append so new turns wait.
		r.writing.Lock()
		r.mu.Lock()
		busy := r.busy
		r.mu.Unlock()
		if busy {
			r.writing.Unlock()
			continue
		}
		message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}
		// Through the transcript backlog, so the note never lands ahead of rows an outage still holds (outage.go).
		err := a.appendHeld(ctx, store, r, r.sessionID(), message)
		if err == nil {
			settings := a.settings(r)
			r.mu.Lock()
			r.shown = max(r.shown, message.GetId())
			r.publish(messageEvent(a.showMessage(settings, message)))
			r.mu.Unlock()
		}
		r.writing.Unlock()
		return err
	}
}

// Steer injects text into the active turn and subagents of session, returning false if idle.
func (d Driver) Steer(ctx context.Context, session, text string) (bool, error) {
	a := d.Agent
	text = strings.TrimSpace(text)
	a.mu.Lock()
	r := a.runs[session]
	a.mu.Unlock()
	if r == nil || text == "" {
		return false, nil
	}
	return a.steerAll(ctx, r, text, false, "", "", byline{author: tools.AuthorOf(ctx)}), nil
}

// Judge evaluates reply against condition using the session's helper model, returning a verdict or transport error.
func (d Driver) Judge(ctx context.Context, _ *config.Config, session, condition, reply string) (runs.Verdict, error) {
	// Read session metadata without loading the session into active memory.
	r := d.Agent.here(session)
	if r == nil {
		store, err := d.Agent.store()
		if err != nil {
			return runs.Verdict{}, err
		}
		record, err := store.Get(ctx, session)
		if err != nil {
			return runs.Verdict{}, err
		}
		r = d.Agent.detached(record)
	}
	judged := d.Agent.judge(ctx, r, &goalState{Goal: condition, Status: agentconfig.GoalActive}, reply)
	if judged.transportFailed {
		return runs.Verdict{}, fmt.Errorf("%s.", judged.reason)
	}
	return runs.Verdict{Done: judged.verdict == verdictDone, Blocked: judged.verdict == verdictBlocked, Reason: judged.reason}, nil
}

// Owns reports whether session has an active, unpaused, unparked standing goal.
func (d Driver) Owns(ctx context.Context, session string) bool {
	a := d.Agent
	g, err := a.loadGoal(ctx, session)
	if err != nil || g == nil || g.Status != agentconfig.GoalActive {
		return false
	}
	if !g.parked() {
		return true
	}
	r := a.here(session)
	return r != nil && !a.goalWaiting(r, g)
}
