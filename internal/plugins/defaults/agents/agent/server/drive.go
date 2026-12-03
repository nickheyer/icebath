package server

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	runs "github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The agent as the runner host sees it: what drives the sessions nobody types into, and the source of the background tasks /bg starts. It
// holds the agent rather than embedding it, so the runner host closing its registrants never closes the agent, which the server it serves
// closes
type Driver struct {
	Agent *Agent
}

// The agent as the driver of the host's runs, which /bg starts its background tasks through
func (a *Agent) Drives(host *runs.Runner) Driver {
	a.runner = host
	return Driver{Agent: a}
}

func (Driver) Sources() []runs.Source {
	return []runs.Source{{Name: backgroundSource, Title: "Background"}}
}

// How long a stopped reply gets to end before the run is given up, and how long a command a run sends gets to start a reply
const (
	stopGrace = 30 * time.Second
	quietly   = 2 * time.Second
)

// Sends the run's text into its session, one made for it with the run's settings when it names none, and follows the reply to its end:
// the last text the agent wrote, why it failed, whether it was stopped or left waiting on an answer nobody gives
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
		// A run only ever feeds a session of its own profile
		return runs.Reply{}, sessions.ErrNotFound
	}
	job.In(id)
	reply := runs.Reply{Session: id}
	r, err := a.run(id)
	if err != nil {
		return reply, err
	}
	// A session a session started is held by the window that holds the session that started it
	if parent := a.here(job.Parent); made && parent != nil && parent != r {
		holder := parent.heldBy()
		r.mu.Lock()
		r.holder = holder
		r.mu.Unlock()
	}
	// A run whose reply waits for the work it leaves going has its turns keep that work inside them, as a query's client waiting alone does
	if job.Finite {
		r.finite.Store(true)
	}
	// A session the run did not make keeps its own settings: what the run asks goes with its message, for its turn alone
	var asked *wants
	if !made {
		if asked, err = d.wants(ctx, r, job); err != nil {
			return reply, err
		}
	}
	if made {
		if job.Model != "" || job.Provider != "" {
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
	events := make(chan *agentv1.WatchResponse, 1024)
	r.mu.Lock()
	r.watchers[events] = struct{}{}
	busy := r.busy
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.watchers, events)
		r.mu.Unlock()
	}()
	text := strings.TrimSpace(job.Text)
	word, _, _ := strings.Cut(text, " ")
	if command, _, ok := a.slash.Command(a.settingsWith(r, asked), text); ok && named.MatchString(word) {
		// A run that asks settings of its own of a session it did not make sends it the commands of skills alone, which run on its settings
		// and whose messages take them for their turns: any other command acts on the session itself, beyond what its limits bound
		if asked != nil && !command.Skill {
			return reply, fmt.Errorf("The run has settings of its own for a session it did not make, so it may send that session the commands "+
				"of skills alone, and /%s is not one. Send it a message instead, or have the run make a session of its own.", command.Name)
		}
		// The turns the command starts, such as a skill's, wait for a failing provider within what the run allows them
		if err := a.Message(unwatching(wanting(ctx, asked), job), id, text, false, false); err != nil {
			return reply, err
		}
		reply = d.follow(ctx, job, r, events, busy, reply)
	} else {
		// The run's message waits its turn behind what the person sent, and the run follows that turn alone: marks of the start and of
		// the end of the turn are put in their place among what the session publishes to the run, so it is told everything of the turn
		// and nothing of another
		t := newTicket()
		begun, ended := &agentv1.WatchResponse{}, &agentv1.WatchResponse{}
		t.opened = func() { mark(r, events, begun) }
		t.told = func(turnEnd) { mark(r, events, ended) }
		if err := a.submit(unwatching(ctx, job), id, queued{text: text, display: job.Display, media: job.Media, scope: job.Scope, auto: true,
			ticket: t, wants: asked}); err != nil {
			return reply, err
		}
		reply = d.await(ctx, job, r, events, t, begun, ended, reply)
	}
	if made && (job.Unattended || reply.Stopped) {
		d.release(reply.Session)
	}
	return reply, nil
}

// What a run asks of the turn of its message in a session it did not make, for that turn alone, the session's own settings left as they
// are: settings over the session's own, among them the tools it may use, its most model calls and its model, provider and effort; and the
// skills its prompt loads
type wants struct {
	settings map[string]any
	skills   []string
	// The run names a model or a provider, so its turn sets the session's fallback state and what its route turned down of reasoning aside,
	// kept here until the turn ends
	routed  bool
	prior   *failover
	refused refusals
}

// What the run asks of its turn in a session it did not make: its settings, its most model calls, its model and effort as the session's
// own would be set, and its skills; nil when it asks nothing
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
	// A run held to its model walks no fallback chain when that model fails
	if job.Pinned {
		values[agentconfig.Fallbacks] = []string{}
	}
	if job.Model != "" || job.Provider != "" {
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

// Key of a context of a run's command line, which holds what the run asks of the turns of the messages it sends the agent
type wantsKey struct{}

// The context of a run's command line, whose messages to the agent take what the run asks of their turns; the context as it is for none
func wanting(ctx context.Context, w *wants) context.Context {
	if w == nil {
		return ctx
	}
	return context.WithValue(ctx, wantsKey{}, w)
}

// What the run whose command line the context is of asks of the turns of its messages, nil for none
func wantsOf(ctx context.Context) *wants {
	w, _ := ctx.Value(wantsKey{}).(*wants)
	return w
}

// Has the turn about to run take what the run of its message asks, the session's fallback state set aside when the run names its own
// model, as for a turn the voice mode model runs
func (a *Agent) want(r *run, w *wants) {
	bound := *w
	r.mu.Lock()
	if bound.routed {
		bound.prior, bound.refused = r.failover, r.refused
		r.failover = r.failover.fresh()
		r.refused = refusals{}
	}
	r.wants = &bound
	r.mu.Unlock()
	a.changed(r)
}

// Lets go of what a run asked of the turn that ran, the session's own settings, route and fallback state in effect again; a reasoning floor
// the run's route learned is kept for that route
func (a *Agent) unwant(r *run) {
	r.mu.Lock()
	w := r.wants
	r.mu.Unlock()
	if w == nil {
		return
	}
	settings := a.settings(r)
	_, route, _ := a.route(r)
	r.mu.Lock()
	r.wants = nil
	floored := false
	if w.routed {
		floored = r.refused.floor
		r.failover, r.refused = w.prior, w.refused
	}
	r.mu.Unlock()
	if floored && route.Model != "" {
		a.auxiliary.Floor(settings.Profile(), route)
	}
	a.changed(r)
}

// Makes the session of a run: in its folder, else the folder of the session it starts from, else the folder sessions of its profile start
// in when nothing names one, such as the main folder of the project the profile works in, under a title not yet taken, hidden from the
// lists from the moment it is made when the run asks it, with the run's settings, its most model calls and its skills kept and the
// messages of the session it starts from carried over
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
		if title, err = store.NextTitle(ctx, job.Profile, job.Title); err != nil {
			return "", err
		}
	}
	// A session made from another's messages is its fork; one a session started, such as a background task, is spawned by it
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
	// A run held to its model walks no fallback chain when that model fails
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

// The messages of the session the model is sent, as a session made from it starts with: at most limit characters of it, the newest
// kept and starting at a message of the person so no tool result is cut from its call; all of it for no limit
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

// Characters a message carries to the model: its text and the arguments of its tool calls
func carried(message *sessionsv1.Message) int {
	n := len([]rune(message.GetText()))
	for _, call := range message.GetToolCalls() {
		n += len([]rune(call.GetArguments()))
	}
	return n
}

// Reads the session's events until the reply the run started has ended, a stop of the run stopping the reply first
func (d Driver) follow(ctx context.Context, job *runs.Run, r *run, events chan *agentv1.WatchResponse, busy bool, reply runs.Reply) runs.Reply {
	a := d.Agent
	started := busy
	// What the session does is told from a reply that started after the command was sent alone: one running as it was sent is another's
	telling := false
	// What the command answers, which the session tells under the line that ran it, is the reply of a command that starts none
	line, _, _ := strings.Cut(strings.TrimSpace(job.Text), "\n")
	answered := echo(line) + "\n\n"
	stopping := ctx.Done()
	var deadline <-chan time.Time
	// A command that started no reply has ended once it returned
	quiet := time.After(quietly)
	for {
		select {
		case <-stopping:
			stopping = nil
			a.Stop(reply.Session)
			reply.Stopped = true
			deadline = time.After(stopGrace)
			continue
		case <-deadline:
			return reply
		case <-quiet:
			// The session being idle ends the run only once nothing it published waits to be read, as a reply the command started may
			// have run and ended meanwhile; till then it is looked at again
			if !started && d.Idle(reply.Session) && len(events) == 0 {
				return reply
			}
			if !started {
				quiet = time.After(quietly)
			}
			continue
		case <-a.ctx.Done():
			reply.Stopped, reply.Failure = true, "icebath stopped before the reply ended."
			return reply
		case event, ok := <-events:
			if !ok {
				// The run fell behind the session: what it wrote is read from the store once the reply ended
				return d.settled(ctx, r, reply)
			}
			job.Touch()
			if telling {
				told(job, event)
			}
			switch e := event.GetEvent().(type) {
			case *agentv1.WatchResponse_Busy:
				if e.Busy {
					started, telling = true, true
				} else if started {
					return reply
				}
			case *agentv1.WatchResponse_Notice:
				switch text := e.Notice; {
				case text == agentlaunch.Stopped:
					reply.Stopped = true
				case strings.HasPrefix(text, agentlaunch.Failed):
					reply.Failure = strings.TrimPrefix(text, agentlaunch.Failed)
				case !started && strings.HasPrefix(text, answered):
					reply.Text = strings.TrimSpace(strings.TrimPrefix(text, answered))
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
			case *agentv1.WatchResponse_Approvals:
				if started && job.Unattended && len(e.Approvals.GetPending()) > 0 {
					reply.Waiting = true
					reply.Failure = cmp.Or(reply.Failure, "The agent asked for an approval nobody is there to give.")
					a.Stop(reply.Session)
				}
			case *agentv1.WatchResponse_Questions:
				if started && job.Unattended && len(e.Questions.GetQuestions()) > 0 {
					reply.Waiting = true
					reply.Failure = cmp.Or(reply.Failure, "The agent asked a question nobody is there to answer.")
					a.Stop(reply.Session)
				}
			}
		}
	}
}

// What a run that sent a message hears of the message's own turn: that it started and how it ended, each once
type ticket struct {
	started chan struct{}
	ended   chan turnEnd
	// Stops its turn while it runs, nil before and after; r.mu held
	stop context.CancelFunc
	// Told that its turn started as it does, before the turn publishes anything, and how it ended as it does, before the session
	// publishes anything more, for what tells the start and the end in their place among what the session publishes; nil for what reads
	// started and ended alone. Each called once, r.mu held
	opened func()
	told   func(turnEnd)
}

// How the turn of a run's message ended: the reply it ended with, why it failed, whether it was stopped or never ran
type turnEnd struct {
	reply   string
	err     error
	stopped bool
	// Kind of the provider's failure the turn ended on, empty for a turn that did not fail on its provider; the provider, and when it
	// said it takes requests again, zero when it named no time
	cause    string
	provider string
	resets   time.Time
	// The turn used every model call it may make and was asked to sum up its work
	exhausted bool
	// Model calls of the turn the model answered
	answered int
}

func newTicket() *ticket {
	return &ticket{started: make(chan struct{}), ended: make(chan turnEnd, 1)}
}

// Its turn started, which stop ends; r.mu held
func (t *ticket) began(stop context.CancelFunc) {
	t.stop = stop
	close(t.started)
	if t.opened != nil {
		t.opened()
	}
}

// Puts the mark among what the session publishes to the run's events, after everything published before it; r.mu held. A run this far
// behind is told nothing more, as a window that far behind is not
func mark(r *run, events chan *agentv1.WatchResponse, sign *agentv1.WatchResponse) {
	if _, watching := r.watchers[events]; !watching {
		return
	}
	select {
	case events <- sign:
	default:
		delete(r.watchers, events)
		close(events)
	}
}

// Its turn ended, or its message was taken out before it ran; r.mu held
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

// Stops the turn of the ticket while it runs, for the cause given, which agent_loop_stopped tells the hooks, or takes its message out of
// the queue before it does; another turn of the session is never touched
func (a *Agent) cancelTicket(r *run, t *ticket, cause string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t.stop != nil {
		if r.halt == "" {
			r.halt = cause
		}
		t.stop()
		return
	}
	if at := slices.IndexFunc(r.queue, func(q queued) bool { return q.ticket == t }); at >= 0 {
		a.settleAdmission(r, r.queue[at].admission)
		r.queue = slices.Delete(r.queue, at, at+1)
		r.unhold()
		t.end(turnEnd{stopped: true})
	}
}

// Follows the turn of the run's message to its end, the turns of what the person sent the session before and after it left alone: what
// the session published between the marks of the start and of the end of the turn is the turn's, every bit of it told before the run is
// over. A stop of the run stops that turn or takes the message out while it waits, and a prompt nobody answers stops it when the run is
// unattended
func (d Driver) await(ctx context.Context, job *runs.Run, r *run, events chan *agentv1.WatchResponse, t *ticket,
	begun, ended *agentv1.WatchResponse, reply runs.Reply) runs.Reply {
	a := d.Agent
	running := false
	stopping := ctx.Done()
	var deadline <-chan time.Time
	// What the ticket alone tells of the start and the end of the turn, read once the run fell behind the session and lost its events
	var started <-chan struct{}
	var over <-chan turnEnd
	finish := func(end turnEnd) runs.Reply {
		reply.Session = r.sessionID()
		reply.Text = cmp.Or(strings.TrimSpace(end.reply), reply.Text)
		reply.Cause, reply.Exhausted = end.cause, end.exhausted
		reply.Provider, reply.Resets, reply.Answered = end.provider, end.resets, end.answered
		switch {
		case end.stopped:
			reply.Stopped = true
		case end.err != nil:
			reply.Failure = cmp.Or(reply.Failure, strings.TrimPrefix(end.err.Error(), agentlaunch.Failed))
		}
		return reply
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
		case event, ok := <-events:
			if !ok {
				// The run fell behind the session; the ticket still tells how the turn starts and ends
				events, over = nil, t.ended
				if !running {
					started = t.started
				}
				continue
			}
			job.Touch()
			switch event {
			case begun:
				running = true
				continue
			case ended:
				// The ticket was told how the turn ended before the mark was put
				return finish(<-t.ended)
			}
			if !running {
				continue
			}
			told(job, event)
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
					reply.Failure = cmp.Or(reply.Failure, "The agent asked for an approval nobody is there to give.")
					a.cancelTicket(r, t, hooks.StopUnattended)
				}
			case *agentv1.WatchResponse_Questions:
				if job.Unattended && len(e.Questions.GetQuestions()) > 0 {
					reply.Waiting = true
					reply.Failure = cmp.Or(reply.Failure, "The agent asked a question nobody is there to answer.")
					a.cancelTicket(r, t, hooks.StopUnattended)
				}
			}
		}
	}
}

// Tells what follows a run the thing its session just did, where something follows it and the thing is one a run is told of
func told(job *runs.Run, event *agentv1.WatchResponse) {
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
		// The reply the run ends with tells that it was stopped or why it failed, which the notices that say so would tell again
		if strings.TrimSpace(e.Notice) == "" || e.Notice == agentlaunch.Stopped || strings.HasPrefix(e.Notice, agentlaunch.Failed) {
			return
		}
		step = runs.Step{Notice: e.Notice}
	default:
		return
	}
	job.Watch(step)
}

// The reply as the store holds it once the session is idle, for a run that lost its events
func (d Driver) settled(ctx context.Context, r *run, reply runs.Reply) runs.Reply {
	for !d.Idle(r.sessionID()) {
		select {
		case <-ctx.Done():
			d.Agent.Stop(r.sessionID())
			reply.Stopped = true
			return reply
		case <-time.After(time.Second):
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

// Lets go of a session made for a run once no window shows it, which stays stored and can be opened again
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

// Whether the session has no reply running and none about to, what waits being held for the person; true for one the agent does not hold
func (d Driver) Idle(session string) bool {
	r := d.Agent.here(session)
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.busy && !r.ready()
}

// Adds the text to the session's transcript as a message of the agent once its reply running is over, shown at once to the windows
// watching it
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
		for !d.Idle(r.sessionID()) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
		// No change of the transcript is written meanwhile, and a reply that began since goes first
		r.writing.Lock()
		r.mu.Lock()
		busy := r.busy
		r.mu.Unlock()
		if busy {
			r.writing.Unlock()
			continue
		}
		message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}
		err := store.Append(ctx, r.sessionID(), message)
		if err == nil {
			r.mu.Lock()
			r.shown = max(r.shown, message.GetId())
			r.publish(messageEvent(message))
			r.mu.Unlock()
		}
		r.writing.Unlock()
		return err
	}
}

// Sends the text to the reply running in the session, read at the next step of its agent and of every subagent under it; false when
// no reply runs there. A session this process does not hold runs no reply, so it is not taken up to be told
func (d Driver) Steer(ctx context.Context, session, text string) (bool, error) {
	a := d.Agent
	text = strings.TrimSpace(text)
	a.mu.Lock()
	r := a.runs[session]
	a.mu.Unlock()
	if r == nil || text == "" {
		return false, nil
	}
	return a.steerAll(ctx, r, text, false, ""), nil
}

// What the goal judge decides of the session's reply against a stop condition, on the session's helper model: done, blocked, or neither
// when the reply has not met it yet; an error saying why when the judge could not be reached, so no caller takes that for a ruling
func (d Driver) Judge(ctx context.Context, _ *config.Config, session, condition, reply string) (runs.Verdict, error) {
	// Judging reads the session's settings alone, so a session this process does not run is read, never taken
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

// Whether a standing goal drives the session now: set, not paused, and not parked waiting on something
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
