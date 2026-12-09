package server

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/acp"
	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const (
	// Option ids editors use for the session options the agent adds: the model that answers the session, and how hard that model thinks
	modelOption  = "model"
	effortOption = "reasoning_effort"
	// The effort choice that leaves the session on its profile effort
	effortDefault = "default"
	// Cap on the models from one provider that an editor is offered
	offeredLimit = 200
	// Text sent in place of words for a message with images and no words, because a message must have some text
	imageOnly = "[image]"
)

// The agent as code editors see it: what answers the people who write in the sessions an editor follows, and what holds such a session
// to the model and the effort its person picks there. It holds the agent rather than embedding it, so the host of the editors never
// closes the agent, which the server it serves closes
type Editors struct {
	Agent *Agent
}

// The agent as what answers in the sessions editors follow
func (a *Agent) Editors() Editors {
	return Editors{Agent: a}
}

// The setting text under the key, unchanged from what the user wrote, with every ${NAME} kept, for display
func writtenText(settings *config.Config, key string) string {
	return strings.TrimSpace(cast.ToString(settings.Written(key)))
}

// The route model for the settings, shown the way the user and the settings write it: the model the key's setting names, a named
// shortcut's model in the form the shortcut writes it, and otherwise the provider's default model in the form the provider settings
// write it
func shownModel(settings *config.Config, instance provider.Instance, key, model string) string {
	named := strings.TrimSpace(settings.GetString(key))
	if found, ok := lookupAlias(settings, named); ok {
		return provider.Written{As: found.writtenModel, Read: found.model}.Put(model)
	}
	if named != "" {
		return provider.Written{As: writtenText(settings, key), Read: named}.Put(model)
	}
	return instance.Model.Put(model)
}

// A profile provider model in the form an editor uses: the provider, a slash and the model
func modelChoice(name, model string) string {
	if name == "" {
		return model
	}
	return name + "/" + model
}

// The session options a user sets from their editor that the agent controls: the model that answers the session, chosen from the models
// the ready profile providers offer in model picker order, and how hard that model thinks
func (e Editors) Options(cfg *config.Config, session *sessionsv1.Session) []acp.Option {
	a := e.Agent
	id := session.GetId()
	own := sessions.OverridesOf(session)
	kept := func(key string) string {
		if own == nil {
			return ""
		}
		value, _ := own.Values[key].(string)
		return value
	}
	// The answering model comes from the session settings: a model chosen for the session, otherwise the model fixed on its first run, and
	// for a session that has not run yet, its profile model. It is shown in the form the settings write it
	settings := cfg.In(session.GetProfile()).With(own.Layer())
	name, model := settings.GetString(agentconfig.Provider), settings.GetString(agentconfig.Model)
	shown, about := writtenText(settings, agentconfig.Model), writtenText(settings, agentconfig.Provider)
	if instance, route, err := a.routeModel(settings, "", name, model); err == nil {
		name, model = instance.ID, cmp.Or(route.Model, model)
		shown, about = shownModel(settings, instance, agentconfig.Model, model), instance.ID
	}
	// Each choice sets the session to the chosen model on the provider that offered it
	held := map[string][2]string{}
	picking := acp.Option{ID: modelOption, Title: "Model", Kind: acp.Model, Value: modelChoice(name, model),
		Set: func(ctx context.Context, value string) (string, error) {
			r, err := a.run(id)
			if err != nil {
				return "", err
			}
			values, note, err := a.modelValues(ctx, r, held[value][0], held[value][1])
			if err != nil {
				return "", err
			}
			return note, a.keepOwn(ctx, r, values)
		}}
	for _, instance := range a.providers.Instances(cfg) {
		// A provider with no account able to take a request now is left out. Accounts are read from storage without renewing anything
		route, err := a.looking().Route(instance, "")
		if err != nil {
			continue
		}
		// The models picked for the provider, each titled in the form its settings write it. When none are picked, the models the
		// provider offered in its last read list
		ids, titles := instance.Models, instance.Listed
		if len(ids) == 0 {
			ids = a.models.Host().Catalog(a.ctx, cfg, route, false).IDs
			titles = ids
		}
		for i, offered := range ids[:min(len(ids), offeredLimit)] {
			value := modelChoice(instance.ID, offered)
			held[value] = [2]string{instance.ID, offered}
			title := offered
			if i < len(titles) {
				title = titles[i]
			}
			picking.Choices = append(picking.Choices, acp.Choice{Value: value, Title: title, About: instance.Label()})
		}
	}
	// The model in use is offered too when it is none of the above, such as one typed by its name
	if model != "" && !slices.ContainsFunc(picking.Choices, func(choice acp.Choice) bool { return choice.Value == picking.Value }) {
		held[picking.Value] = [2]string{name, model}
		picking.Choices = append([]acp.Choice{{Value: picking.Value, Title: cmp.Or(shown, model), About: cmp.Or(about, name)}}, picking.Choices...)
	}
	thinking := acp.Option{ID: effortOption, Title: "Reasoning effort", Kind: acp.Thought, Value: effortDefault,
		Choices: []acp.Choice{{Value: effortDefault, Title: "Default", About: "The profile's reasoning effort"}},
		Set: func(ctx context.Context, value string) (string, error) {
			_, err := a.SetEffort(ctx, id, value, value == effortDefault)
			return "", err
		}}
	for _, level := range provider.EffortChoices() {
		thinking.Choices = append(thinking.Choices, acp.Choice{Value: level.Value, Title: level.Title, About: level.About})
		if level.Value == kept(agentconfig.ReasoningEffort) {
			thinking.Value = level.Value
		}
	}
	if len(picking.Choices) == 0 {
		return []acp.Option{thinking}
	}
	return []acp.Option{picking, thinking}
}

// Saves the values as the session's own settings on top of its profile settings. A nil value drops its key
func (e Editors) Keep(ctx context.Context, session string, values map[string]any) error {
	r, err := e.Agent.run(session)
	if err != nil {
		return err
	}
	return e.Agent.keepOwn(ctx, r, values)
}

// Watch shows the session to an editor the same way the app shows it to a window: the editor is counted among the windows that keep the
// session open, gets what the session showed as the window opened, the session's current state and what waits on the user there, and
// after that everything the session does, which waits in the window's backlog however far behind the editor falls.
func (e Editors) Watch(ctx context.Context, session, editor string) (acp.Window, acp.Shown, error) {
	a := e.Agent
	r, err := a.run(session)
	if err != nil {
		return nil, acp.Shown{}, err
	}
	store, err := a.store()
	if err != nil {
		return nil, acp.Shown{}, err
	}
	if err := a.attach(r, editor); err != nil {
		return nil, acp.Shown{}, err
	}
	w := &window{agent: a, run: r, editor: editor, events: make(chan *agentv1.WatchResponse), behind: newBacklog(), told: make(chan acp.Event),
		marks: map[*agentv1.WatchResponse]acp.End{}, turns: map[string]*ticket{}}
	w.ctx, w.cancel = context.WithCancel(ctx)
	state := a.state(r)
	// The session's shown content and the window's place among the watchers are taken in one step, so the window reports everything that
	// came after and nothing twice
	var shown acp.Shown
	var questions *agentv1.Questions
	err = a.replayed(ctx, r, store, r.sessionID, func(messages []*sessionsv1.Message) {
		shown = acp.Shown{Messages: messages, Writing: r.text.String(), Thinking: r.reasoning.String(), Busy: r.busy}
		r.watchers[w.events] = w.behind
		questions = r.questions
	})
	if err != nil {
		w.leave()
		return nil, acp.Shown{}, err
	}
	prompts := a.approvals.Pending(r.sessionID())
	if !a.aside(func() { w.tell(state, prompts, questions) }) {
		w.leave()
		return nil, acp.Shown{}, connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
	}
	return w, shown, nil
}

// A window is a session shown in an editor: the editor gets everything the session does in order, and what the editor sends goes into the
// session the same way a window's message goes.
type window struct {
	agent  *Agent
	run    *run
	editor string
	ctx    context.Context
	cancel context.CancelFunc
	// The session's events reach the window through its backlog, however far behind the editor falls, together with the marks that the
	// window puts in to end each turn its messages started. The channel is closed once the run is released. Told carries the editor's events
	events chan *agentv1.WatchResponse
	behind *backlog
	told   chan acp.Event
	left   sync.Once

	mu sync.Mutex
	// The end each mark reports, and the turn for each editor message that waits or runs, by message id
	marks map[*agentv1.WatchResponse]acp.End
	turns map[string]*ticket
}

func (w *window) Events() <-chan acp.Event {
	return w.told
}

// Takes the window off the session: the editor receives nothing more, and the session is released once nothing else watches it
func (w *window) leave() {
	w.left.Do(func() {
		w.cancel()
		w.run.mu.Lock()
		delete(w.run.watchers, w.events)
		w.run.mu.Unlock()
		w.agent.detach(w.run, w.editor)
	})
}

func (w *window) Close() {
	w.leave()
}

// tell shows the editor the session's current state as the window opens, then everything the session does until the window closes or the
// agent releases the session, which the editor then hears. An editor that falls behind is never dropped: what it has not taken yet waits
// in the window's backlog.
func (w *window) tell(state *agentv1.WatchResponse, prompts []approvals.Prompt, questions *agentv1.Questions) {
	defer close(w.told)
	defer w.leave()
	a := w.agent
	say := func(event acp.Event) bool {
		select {
		case w.told <- event:
			return true
		case <-w.ctx.Done():
			return false
		case <-a.ctx.Done():
			return false
		}
	}
	if event, is := editorEvent(state); is && !say(event) {
		return
	}
	if len(prompts) > 0 && !say(acp.Event{Prompted: true, Approvals: editorApprovals(approvalsEvent(prompts).GetApprovals())}) {
		return
	}
	if asked := editorQuestions(questions); asked != nil && !say(acp.Event{Asked: true, Questions: asked}) {
		return
	}
	held := time.NewTicker(heldEvery)
	defer held.Stop()
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-a.ctx.Done():
			return
		case <-held.C:
			// A session the agent closed sends nothing more. Holding it again later starts a separate run
			if !a.holds(w.run) {
				say(acp.Event{Notice: "The session was closed, so this editor no longer gets its updates. Load it again to continue."})
				return
			}
		case <-w.behind.wake:
			if !w.pass(say) {
				return
			}
		case <-w.events:
			// The run was released: the editor gets what the run did before, then hears that the session closed
			if w.pass(say) {
				say(acp.Event{Notice: "The session was closed, so this editor no longer gets its updates. Load it again to continue."})
			}
			return
		}
	}
}

// pass sends the editor what waits in the window's backlog, in order, and reports false once the editor no longer takes events.
func (w *window) pass(say func(acp.Event) bool) bool {
	w.run.mu.Lock()
	taken := w.behind.take()
	w.run.mu.Unlock()
	for _, event := range taken {
		w.mu.Lock()
		end, marked := w.marks[event]
		delete(w.marks, event)
		w.mu.Unlock()
		if marked {
			if !say(acp.Event{Ended: &end}) {
				return false
			}
			continue
		}
		told, is := editorEvent(event)
		if !is {
			continue
		}
		if told.Failure != "" {
			told.Sent = w.sent(told.Failure)
		}
		if !say(told) {
			return false
		}
	}
	return true
}

// Whether a message the window sent started the reply that failed for the reason given, which the end of that message tells in place of
// the reply. That end is put in among what the session publishes in the same step as the failure, so once the step is over the end of
// such a message waits among the marks
func (w *window) sent(failure string) bool {
	w.run.mu.Lock()
	defer w.run.mu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, end := range w.marks {
		if end.Failure == failure {
			return true
		}
	}
	return false
}

// Adds the end of the work an editor message started to the session's published events, so the editor hears about it after everything
// the session did before. r.mu held
func (w *window) mark(end acp.End) {
	sign := &agentv1.WatchResponse{}
	w.mu.Lock()
	delete(w.turns, end.ID)
	w.marks[sign] = end
	w.mu.Unlock()
	mark(w.run, w.events, sign)
}

// Sends what a user wrote in the editor into the session, the same way a window message goes: a command runs, and anything else waits
// its turn, steers the reply or stops it, following the session's settings. The editor hears about the end under the message id once
// the work started by the message has ended, which is right after sending for a message that does not start a turn
func (w *window) Send(ctx context.Context, said acp.Said) error {
	a, r := w.agent, w.run
	turn := newTicket()
	turn.told = func(end turnEnd) {
		told := acp.End{ID: said.ID, Stopped: end.stopped}
		if end.err != nil && !end.stopped {
			told.Failure = strings.TrimPrefix(end.err.Error(), agentlaunch.Failed)
		}
		w.mark(told)
	}
	w.mu.Lock()
	w.turns[said.ID] = turn
	w.mu.Unlock()
	text := said.Text
	if strings.TrimSpace(text) == "" && len(said.Media) > 0 {
		text = imageOnly
	}
	err := a.wrote(ctx, r.sessionID(), writing{text: text, media: said.Media, platform: said.ID, turn: turn, surface: acp.Source})
	r.mu.Lock()
	defer r.mu.Unlock()
	// A message that waits its turn, began it, or already had its end reported, such as a message taken out of the queue at once, has
	// its end reported through that path
	waits := len(turn.ended) > 0 || slices.ContainsFunc(r.queue, func(q queued) bool { return q.ticket == turn })
	select {
	case <-turn.started:
		waits = true
	default:
	}
	switch {
	case err != nil:
		w.mu.Lock()
		delete(w.turns, said.ID)
		w.mu.Unlock()
	case !waits:
		w.mark(acp.End{ID: said.ID})
	}
	return err
}

// Stops what the message with the given id started: its reply while that runs, or the message itself while it waits. With no id, stops
// the running reply in the session
func (w *window) Stop(id string) {
	if id == "" {
		w.agent.Stop(w.run.sessionID())
		return
	}
	w.mu.Lock()
	turn := w.turns[id]
	w.mu.Unlock()
	if turn != nil {
		w.agent.cancelTicket(w.run, turn, hooks.StopAsked)
	}
}

// Answers the approval prompt with the given id, using one of the choices it takes
func (w *window) Approve(id, choice string) error {
	var err error
	if choice == approvals.Deny {
		_, err = w.agent.Deny(w.run.sessionID(), approvals.Answer{ID: id})
	} else {
		_, err = w.agent.Approve(w.run.sessionID(), approvals.Answer{ID: id, Choice: choice})
	}
	return err
}

// Answers one question in the set the agent asked. A command that asked the question continues in the window context's language, or the
// session language when that context does not carry one
func (w *window) Answer(set, question string, values []string) error {
	_, err := w.agent.Answer(w.ctx, w.run.sessionID(), set, question, values)
	return err
}

// The editor event for an event in its session, false when an editor does not receive that event
func editorEvent(event *agentv1.WatchResponse) (acp.Event, bool) {
	switch e := event.GetEvent().(type) {
	case *agentv1.WatchResponse_Delta:
		told := acp.Event{Delta: e.Delta.GetText(), Reasoning: e.Delta.GetReasoning(), Restart: e.Delta.GetRestart()}
		return told, told.Delta != "" || told.Reasoning != "" || told.Restart
	case *agentv1.WatchResponse_Message:
		return acp.Event{Message: e.Message}, true
	case *agentv1.WatchResponse_Progress:
		return acp.Event{Progress: &acp.Progress{Call: e.Progress.GetToolCallId(), Message: e.Progress.GetMessage()}}, true
	case *agentv1.WatchResponse_Approvals:
		return acp.Event{Prompted: true, Approvals: editorApprovals(e.Approvals)}, true
	case *agentv1.WatchResponse_Questions:
		return acp.Event{Asked: true, Questions: editorQuestions(e.Questions)}, true
	case *agentv1.WatchResponse_Continued:
		return acp.Event{Continued: e.Continued}, e.Continued != ""
	case *agentv1.WatchResponse_Notice:
		switch text := e.Notice; {
		case text == agentlaunch.Stopped:
			return acp.Event{Stopped: true}, true
		case strings.HasPrefix(text, agentlaunch.Failed):
			return acp.Event{Failure: strings.TrimPrefix(text, agentlaunch.Failed)}, true
		case strings.TrimSpace(text) != "":
			return acp.Event{Notice: text}, true
		}
	case *agentv1.WatchResponse_State:
		return acp.Event{State: &acp.State{Used: e.State.GetContextUsed(), Window: e.State.GetContextMax(), Cost: e.State.GetCost()}}, true
	case *agentv1.WatchResponse_Title:
		return acp.Event{Title: e.Title}, strings.TrimSpace(e.Title) != ""
	}
	return acp.Event{}, false
}

// The waiting approval prompts, in the form an editor asks them, each with the file changes it covers
func editorApprovals(waiting *agentv1.Approvals) []acp.Approval {
	var out []acp.Approval
	for _, p := range waiting.GetPending() {
		approval := acp.Approval{ID: p.GetId(), Command: p.GetCommand(), Reason: p.GetReason(), Title: p.GetTitle()}
		for _, choice := range p.GetChoices() {
			approval.Choices = append(approval.Choices, acp.Choice{Value: choice.GetValue(), Title: choice.GetLabel()})
		}
		for _, edit := range p.GetEdits() {
			approval.Edits = append(approval.Edits, tools.Edit{Path: edit.GetPath(), Before: edit.Before, After: edit.After})
		}
		out = append(out, approval)
	}
	return out
}

// The unanswered questions the agent waits on, in the form an editor asks them. nil once no question is left
func editorQuestions(set *agentv1.Questions) *acp.Questions {
	if set.GetId() == "" {
		return nil
	}
	out := &acp.Questions{ID: set.GetId(), From: set.GetFrom()}
	for _, q := range set.GetQuestions() {
		if _, answered := set.GetAnswers()[q.GetId()]; answered {
			continue
		}
		out.Questions = append(out.Questions, acp.Question{ID: q.GetId(), Text: q.GetText(), Choices: q.GetChoices(), Multi: q.GetMultiSelect()})
	}
	if len(out.Questions) == 0 {
		return nil
	}
	return out
}
