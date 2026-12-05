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
	// Ids editors know the options of a session the agent brings by: the model that answers it, and how hard that model thinks
	modelOption  = "model"
	effortOption = "reasoning_effort"
	// The choice of effort of a session held to none, which thinks as hard as its profile says
	effortDefault = "default"
	// Most models of one provider an editor is offered
	offeredLimit = 200
	// What a message that carries images and no words says in their place, as a message has to say something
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

// Text of the setting under the key as the user wrote it, every ${NAME} kept: what is shown of it
func writtenText(settings *config.Config, key string) string {
	return strings.TrimSpace(cast.ToString(settings.Written(key)))
}

// Model a route the settings name runs on as a user reads it, as the settings write it: the model the setting under the key names, a
// shortcut it names as the shortcut writes its model, otherwise the default model of the provider as the provider's settings write it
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

// A model of a provider of the profile as an editor names it: the provider, a slash and the model
func modelChoice(name, model string) string {
	if name == "" {
		return model
	}
	return name + "/" + model
}

// What a user sets on a session from their editor that the agent decides: the model that answers it, among those the providers of the
// profile that are ready offer as the model picker lists them, and how hard that model thinks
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
	// The model that answers is the one of the session's settings: one chosen for it, otherwise the one it was fixed with when it first
	// ran, otherwise for a session that has not run yet the one of its profile. It is shown as the settings write it
	settings := cfg.In(session.GetProfile()).With(own.Layer())
	name, model := settings.GetString(agentconfig.Provider), settings.GetString(agentconfig.Model)
	shown, about := writtenText(settings, agentconfig.Model), writtenText(settings, agentconfig.Provider)
	if instance, route, err := a.routeModel(settings, "", name, model); err == nil {
		name, model = instance.ID, cmp.Or(route.Model, model)
		shown, about = shownModel(settings, instance, agentconfig.Model, model), instance.ID
	}
	// Each choice holds the session to the model of the provider it was offered for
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
		// A provider whose accounts can't take a request now is no choice, read as kept, nothing renewed
		route, err := a.looking()(instance, "")
		if err != nil {
			continue
		}
		// The models picked for the provider, each titled as its settings write it, otherwise those it offers as its list was last read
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

// Keeps the values as the session's own settings over its profile's, a nil value letting go of its key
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
	// What the session showed and the window's place among the watchers are taken in one step, so the window tells all that came after
	// and nothing of it twice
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
	// The end each mark tells of, and the turn of each message of the editor that waits or runs, by the id of the message
	marks map[*agentv1.WatchResponse]acp.End
	turns map[string]*ticket
}

func (w *window) Events() <-chan acp.Event {
	return w.told
}

// Takes the window off the session: the editor is told nothing more, and the session is let go of once nothing else watches it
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
			// A session the agent closed says nothing more, and one held again later is another run of it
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

// Puts the end of what a message of the editor started among what the session publishes, so the editor is told of it after everything
// the session did before it; r.mu held
func (w *window) mark(end acp.End) {
	sign := &agentv1.WatchResponse{}
	w.mu.Lock()
	delete(w.turns, end.ID)
	w.marks[sign] = end
	w.mu.Unlock()
	mark(w.run, w.events, sign)
}

// Sends what a user wrote in the editor into the session, as a window's message goes: a command runs, anything else waits its turn,
// steers the reply or stops it as the session's settings say. The editor is told under the id of the message once what it started has
// ended, which for a message that starts no turn of its own is as soon as it was sent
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
	// A message that waits its turn, began it or was told its end already, such as one taken out of the queue at once, has its end
	// told that way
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

// Stops what the message of the id started, its reply while that runs or the message itself while it waits. With no id, the reply
// running in the session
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

// Answers the approval prompt of the id with one of the choices it takes
func (w *window) Approve(id, choice string) error {
	var err error
	if choice == approvals.Deny {
		_, err = w.agent.Deny(w.run.sessionID(), approvals.Answer{ID: id})
	} else {
		_, err = w.agent.Approve(w.run.sessionID(), approvals.Answer{ID: id, Choice: choice})
	}
	return err
}

// Answers one question of the set the agent asked
func (w *window) Answer(set, question string, values []string) error {
	_, err := w.agent.Answer(w.run.sessionID(), set, question, values)
	return err
}

// What an editor hears of an event of its session, false for one an editor is not told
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

// The approval prompts waiting as an editor asks them, each with the changes to files it is about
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

// The questions the agent waits on that have no answer yet, as an editor asks them. nil once none is left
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
