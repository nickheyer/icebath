package server

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/acp"
	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const (
	// ACP option IDs for session model, reasoning effort, service tier and approval mode.
	modelOption     = "model"
	effortOption    = "reasoning_effort"
	tierOption      = "service_tier"
	approvalsOption = "approvals"
	// Effort value that reverts a session to the profile default.
	effortDefault = "default"
	// Maximum models offered per provider in the editor model picker.
	offeredLimit = 200
	// Placeholder text sent for media-only messages.
	imageOnly = "[image]"
)

// Editors adapts Agent for ACP code editors, managing session options and live windows without exposing Close.
type Editors struct {
	Agent *Agent
}

// Editors returns an Editors adapter for a.
func (a *Agent) Editors() Editors {
	return Editors{Agent: a}
}

// writtenText returns the raw configured value for key, preserving ${NAME} variable references.
func writtenText(settings *config.Config, key string) string {
	return strings.TrimSpace(cast.ToString(settings.Written(key)))
}

// shownModel formats model using the reference syntax written in settings or the provider config.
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

// modelChoice formats a provider/model identifier for editor option values.
func modelChoice(name, model string) string {
	if name == "" {
		return model
	}
	return name + "/" + model
}

// Options returns the ACP model and reasoning effort options for session.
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
	// The active model comes from session overrides, first-run model, or profile defaults.
	settings := cfg.In(session.GetProfile()).With(own.Layer())
	name, model := settings.GetString(agentconfig.Provider), settings.GetString(agentconfig.Model)
	shown, about := writtenText(settings, agentconfig.Model), writtenText(settings, agentconfig.Provider)
	speeding := a.tiers(settings, id, provider.Route{}, false)
	if instance, route, err := a.routeModel(settings, "", name, model); err == nil {
		name, model = instance.ID, cmp.Or(route.Model, model)
		shown, about = shownModel(settings, instance, agentconfig.Model, model), instance.ID
		speeding = a.tiers(settings, id, route, true)
	}
	// Each choice updates the session's model and provider overrides.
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
		// Skip providers without ready credentials using stored accounts without refreshing.
		route, err := a.looking().Route(instance, "")
		if err != nil {
			continue
		}
		// Use configured provider model list and titles, falling back to the cached catalog.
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
	// If the active model is not in the catalog choices, prepend it.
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
		return []acp.Option{thinking, speeding, a.asks(settings, id)}
	}
	return []acp.Option{picking, thinking, speeding, a.asks(settings, id)}
}

// asks returns the approval mode selector for session id (profile default or a session override). Changes run through
// /approvals --session so relaxing approvals follows the same guard rules. Modes weaker than the managed policy pin are omitted,
// and when approvals are disabled process-wide the option is hidden.
func (a *Agent) asks(settings *config.Config, id string) acp.Option {
	option := acp.Option{ID: approvalsOption, Title: "Approvals", Value: cmp.Or(a.approvals.Own(settings, id), approvalsDefault),
		Choices: []acp.Choice{{Value: approvalsDefault, Title: "Profile default",
			About: "Ask as the profile does (" + approvals.ModeShown(settings) + ")"}},
		Set: func(ctx context.Context, value string) (string, error) {
			return a.Approvals(ctx, id, value+" --session")
		}}
	pin := approvals.Pinned(settings)
	for _, mode := range approvalsconfig.Modes() {
		if pin != "" && approvals.Asking(mode.Value) < approvals.Asking(pin) {
			continue
		}
		option.Choices = append(option.Choices, acp.Choice{Value: mode.Value, Title: mode.Title, About: mode.About})
	}
	if a.approvals.Launching(settings) {
		option.Off = a.approvals.Winning(settings)
	}
	return option
}

// tiers returns the service tier option of session id: the speeds its model can answer at, and the one in force. A model without a
// faster tier, or one that could not be routed, gets the option with Off set, so an editor is not shown it and a pick is refused.
func (a *Agent) tiers(settings *config.Config, id string, route provider.Route, routed bool) acp.Option {
	current := provider.TierWord(speedTier(settings))
	option := acp.Option{ID: tierOption, Title: "Service tier", Value: current,
		Set: func(ctx context.Context, value string) (string, error) { return a.SetSpeed(ctx, id, value, false) }}
	if routed {
		// Cached facts only: the options are read again after every state change.
		facts := a.facts(models.Offline(a.ctx), settings, route)
		for _, speed := range provider.SpeedChoices() {
			tier, err := provider.Tier(speed.Value)
			if speed.Value == provider.SpeedNormal || err == nil && len(speedFields(windowed(tier), facts, route.Mode)) > 0 {
				option.Choices = append(option.Choices, acp.Choice{Value: speed.Value, Title: speed.Title, About: speed.About})
			}
		}
	}
	if len(option.Choices) < 2 {
		option.Choices = nil
		option.Off = "The session's model has no faster service tier, so the tier stays normal. Pick a model that has one first."
		return option
	}
	// A speed kept from another model is shown as what it is, never as normal.
	if !slices.ContainsFunc(option.Choices, func(choice acp.Choice) bool { return choice.Value == current }) {
		option.Choices = append(option.Choices, acp.Choice{Value: current, Title: provider.SpeedTitle(current) + " (unavailable for this model)"})
	}
	return option
}

// Keep persists session-level setting overrides, deleting keys with nil values.
func (e Editors) Keep(ctx context.Context, session string, values map[string]any) error {
	r, err := e.Agent.run(session)
	if err != nil {
		return err
	}
	return e.Agent.keepOwn(ctx, r, values)
}

// Watch attaches an ACP window to session, returning the current transcript snapshot and streaming subsequent events via a backlog.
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
	if err := a.attachOpening(r, editor); err != nil {
		return nil, acp.Shown{}, err
	}
	// A session ended because its last editor left is live again with an editor in it (left.go).
	a.reopenEditor(ctx, store, r.sessionID())
	first := place{run: r, events: make(chan *agentv1.WatchResponse), behind: newBacklog()}
	w := &window{agent: a, editor: editor, trail: []place{first}, told: make(chan acp.Event), marks: map[*agentv1.WatchResponse]acp.End{},
		turns: map[string]*ticket{}, poke: make(chan struct{}, 1)}
	w.ctx, w.cancel = context.WithCancel(ctx)
	state := a.state(r)
	// Capture snapshot and register watcher atomically to avoid missed or duplicate events.
	var shown acp.Shown
	var questions *agentv1.Questions
	err = a.replayed(ctx, r, store, r.sessionID, func(messages []*sessionsv1.Message) {
		shown = acp.Shown{Messages: messages, Writing: r.text.String(), Thinking: r.reasoning.String(), Busy: r.busy}
		r.watchers[first.events] = first.behind
		r.streamOpened()
		questions = r.questions
	})
	if err != nil {
		r.mu.Lock()
		r.streamOpened()
		r.mu.Unlock()
		w.leave()
		return nil, acp.Shown{}, err
	}
	// A turn lost when icebath stopped blocks the session: the editor is told at once why its next prompt will be refused.
	if block := a.blocked(ctx, r); block != nil {
		r.mu.Lock()
		first.behind.add(notedEvent(&agentv1.Notice{Kind: agentv1.NoticeKind_NOTICE_KIND_REFUSED, Text: refused(ctx, block)}))
		r.mu.Unlock()
	}
	prompts := a.approvals.Pending(r.sessionID())
	if !a.aside(func() { w.tell(state, prompts, questions) }) {
		w.leave()
		return nil, acp.Shown{}, connect.NewError(connect.CodeUnavailable, "icebath is shutting down.")
	}
	return w, shown, nil
}

// window streams session events and handles editor input for a single attached ACP client.
type window struct {
	agent  *Agent
	editor string
	ctx    context.Context
	cancel context.CancelFunc
	// told forwards converted ACP events to the editor.
	told chan acp.Event
	left sync.Once

	mu sync.Mutex
	// Runs the window watches, in the order it came to them. The first is the run whose events go to the editor, and the last the
	// run the window is on, which takes what the editor sends. A session ended for a new one puts the run of the new session at the
	// end (move), and the first goes once it closed and everything it said went out (advance).
	trail []place
	// Pending turn-end marks and active tickets keyed by editor message ID.
	marks map[*agentv1.WatchResponse]acp.End
	turns map[string]*ticket
	// Turn ends of a run whose events the window forwards no more, which go to the editor on their own once poke wakes tell.
	late []acp.End
	poke chan struct{}
}

// place is one run a window watches, with the channel and backlog its events and turn-end marks arrive on.
type place struct {
	run    *run
	events chan *agentv1.WatchResponse
	behind *backlog
}

func (w *window) Events() <-chan acp.Event {
	return w.told
}

// watching returns the run the window is on with the channel and backlog its events arrive on.
func (w *window) watching() (*run, chan *agentv1.WatchResponse, *backlog) {
	w.mu.Lock()
	defer w.mu.Unlock()
	at := w.trail[len(w.trail)-1]
	return at.run, at.events, at.behind
}

// forwarding returns the place whose events go to the editor.
func (w *window) forwarding() place {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.trail[0]
}

// advance leaves the place whose events went to the editor for the one the window came to after it, and reports false when there
// is none.
func (w *window) advance() (place, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.trail) < 2 {
		return place{}, false
	}
	w.trail = w.trail[1:]
	return w.trail[0], true
}

// watched returns the run the window watches.
func (w *window) watched() *run {
	r, _, _ := w.watching()
	return r
}

// move hands the window to next, the run of the session that replaces the one it watches. The window keeps its place on the old
// run until that run closes, so what the old run still says reaches the editor first.
func (w *window) move(next *run) error {
	a := w.agent
	old := w.watched()
	// The editor leaves the old run first, so the move never counts as one more session open in the editor.
	a.detach(old, w.editor)
	if err := a.attachOpening(next, w.editor); err != nil {
		if again := a.attach(old, w.editor); again != nil {
			log.Debug().Str("session", old.sessionID()).Err(again).Msg("Could not put the editor back on the session it was leaving")
		}
		return err
	}
	events, behind := make(chan *agentv1.WatchResponse), newBacklog()
	state := a.state(next)
	next.mu.Lock()
	next.watchers[events] = behind
	next.streamOpened()
	behind.add(state)
	next.mu.Unlock()
	w.mu.Lock()
	w.trail = append(w.trail, place{run: next, events: events, behind: behind})
	w.mu.Unlock()
	return nil
}

// leave detaches the window and releases the session if no other clients remain.
func (w *window) leave() {
	w.left.Do(func() {
		w.cancel()
		w.mu.Lock()
		trail := slices.Clone(w.trail)
		w.mu.Unlock()
		// The window stops watching every run it still had a place on: the one it is on, and each it left that has not closed yet.
		for _, at := range trail {
			at.run.mu.Lock()
			delete(at.run.watchers, at.events)
			at.run.mu.Unlock()
		}
		r := trail[len(trail)-1].run
		w.agent.detach(r, w.editor)
		// The session an editor created ends when its last editor leaves it with nothing running or waiting (left.go).
		w.agent.editorLeft(r.sessionID())
	})
}

func (w *window) Close() {
	w.leave()
}

// tell sends initial session state and prompts, then forwards backlogged events until the window or session closes.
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
	at := w.forwarding()
	// gone handles a released run: what it still holds goes out, then the window follows the run it was moved to next, or tells the
	// editor that the session closed. It reports whether the window goes on.
	gone := func() bool {
		if !w.pass(at.run, at.behind, say) {
			return false
		}
		next, moved := w.advance()
		if !moved {
			say(acp.Event{Notice: "The session was closed, so this editor no longer gets its updates. Load it again to continue."})
			return false
		}
		at = next
		// What the new run said before the window followed it is waiting already.
		return w.pass(at.run, at.behind, say)
	}
	for {
		select {
		case <-w.ctx.Done():
			return
		case <-a.ctx.Done():
			return
		case <-held.C:
			// Stop streaming once the agent releases the session.
			if !a.holds(at.run) && !gone() {
				return
			}
		case <-at.behind.wake:
			if !w.pass(at.run, at.behind, say) {
				return
			}
		case <-at.events:
			if !gone() {
				return
			}
		case <-w.poke:
			w.mu.Lock()
			late := w.late
			w.late = nil
			w.mu.Unlock()
			for _, end := range late {
				if !say(acp.Event{Ended: &end}) {
					return
				}
			}
		}
	}
}

// pass drains the events waiting in behind for run r, converts them to ACP events, and returns false if the editor stops receiving.
func (w *window) pass(r *run, behind *backlog, say func(acp.Event) bool) bool {
	r.mu.Lock()
	taken := behind.take()
	r.mu.Unlock()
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
		// Another client ended the session for a new one: the editor goes on with the new one, as it does after its own /new.
		if renewed := event.GetRenewed(); renewed != "" && w.watched() == r {
			if next, err := w.agent.run(renewed); err != nil {
				log.Debug().Str("session", renewed).Err(err).Msg("Could not open the session that replaced the editor's session")
			} else if err := w.move(next); err != nil {
				log.Debug().Str("session", renewed).Err(err).Msg("Could not move the editor to the session that replaced its session")
			}
		}
		told, is := editorEvent(event)
		if !is {
			continue
		}
		if told.Failure != "" {
			told.Sent = w.sent(r, told.Failure)
		}
		if !say(told) {
			return false
		}
	}
	return true
}

// sent reports whether a failure message matches a turn-end mark queued in the current batch of r's events.
func (w *window) sent(r *run, failure string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, end := range w.marks {
		if end.Failure == failure {
			return true
		}
	}
	return false
}

// mark queues the turn-end event for end among the events of r, the run the turn belongs to, so it reaches the editor behind
// everything that turn said. The caller holds r.mu. A turn of a run whose events the window forwards no more (r is nil for a turn
// that never reached a run) has nothing left to come out behind, so its end goes to the editor on its own.
func (w *window) mark(r *run, end acp.End) {
	sign := &agentv1.WatchResponse{}
	w.mu.Lock()
	delete(w.turns, end.ID)
	var events chan *agentv1.WatchResponse
	for _, at := range w.trail {
		if at.run == r {
			events = at.events
			break
		}
	}
	if r != nil && events != nil {
		if _, watching := r.watchers[events]; watching {
			w.marks[sign] = end
			w.mu.Unlock()
			mark(r, events, sign)
			return
		}
	}
	w.late = append(w.late, end)
	w.mu.Unlock()
	select {
	case w.poke <- struct{}{}:
	default:
	}
}

// Send routes an editor message into the session and emits an acp.End event when its turn completes.
func (w *window) Send(ctx context.Context, said acp.Said) error {
	a, r := w.agent, w.watched()
	turn := newTicket()
	// The end is told under the lock of the run that holds the turn then, which is another run than r once the message moved along
	// with its session, and its mark goes among that run's events.
	turn.told = func(end turnEnd) {
		told := acp.End{ID: said.ID, Stopped: end.stopped}
		if end.err != nil && !end.stopped {
			told.Failure = end.err.Error()
		}
		w.mark(turn.owner.Load(), told)
	}
	w.mu.Lock()
	w.turns[said.ID] = turn
	w.mu.Unlock()
	text := said.Text
	if strings.TrimSpace(text) == "" && len(said.Media) > 0 {
		text = imageOnly
	}
	// A command the editor has an action of its own for is answered by name, never sent to the model.
	if answer, own := editorAnswer(text); own && len(said.Media) == 0 {
		line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
		r.mu.Lock()
		defer r.mu.Unlock()
		a.answered(r, line, answer, true)
		w.mark(r, acp.End{ID: said.ID})
		return nil
	}
	// A command that replaces the session takes this window along (renew.go).
	err := a.wrote(context.WithValue(ctx, movesKey{}, w), r.sessionID(), writing{text: text, media: said.Media, platform: said.ID, turn: turn,
		surface: acp.Source})
	// Messages queued, started, or already ended report their end via turn.told. A message that waits for a turn was queued on a
	// run, which holds its ticket since: the run it was sent to, or the session's next one. That run's lock guards the ticket, and
	// the lock is taken again when the message moved on meanwhile.
	held := r
	for {
		held.mu.Lock()
		owner := turn.owner.Load()
		if owner == nil || owner == held {
			break
		}
		held.mu.Unlock()
		held = owner
	}
	waits := len(turn.ended) > 0 || slices.ContainsFunc(held.queue, func(q queued) bool { return q.ticket == turn })
	select {
	case <-turn.started:
		waits = true
	default:
	}
	held.mu.Unlock()
	switch {
	case err != nil:
		w.mu.Lock()
		delete(w.turns, said.ID)
		w.mu.Unlock()
	case !waits:
		// A command ran instead of a turn. Its mark goes to the run the window is on after the command, which is the new session's
		// when the command replaced it.
		now := w.watched()
		now.mu.Lock()
		w.mark(now, acp.End{ID: said.ID})
		now.mu.Unlock()
	}
	return err
}

// Stop cancels the turn started by message id, or the active reply if id is empty.
func (w *window) Stop(id string) {
	r := w.watched()
	if id == "" {
		w.agent.Stop(r.sessionID())
		return
	}
	w.mu.Lock()
	turn := w.turns[id]
	w.mu.Unlock()
	if turn != nil {
		w.agent.cancelTicket(r, turn, hooks.StopAsked)
	}
}

// Approve submits a choice or denial for approval prompt id.
func (w *window) Approve(id, choice string) error {
	var err error
	if choice == approvals.Deny {
		_, err = w.agent.Deny(w.watched().sessionID(), approvals.Answer{ID: id})
	} else {
		_, err = w.agent.Approve(w.ctx, w.watched().sessionID(), approvals.Answer{ID: id, Choice: choice})
	}
	return err
}

// Answer submits user answers for a question in set using the window context's language.
func (w *window) Answer(set, question string, values []string) error {
	_, err := w.agent.Answer(w.ctx, w.watched().sessionID(), set, question, values)
	return err
}

// editorEvent converts a WatchResponse into an acp.Event, returning false for internal-only events.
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
	case *agentv1.WatchResponse_Renewed:
		return acp.Event{Renewed: e.Renewed}, e.Renewed != ""
	case *agentv1.WatchResponse_Notice:
		if strings.TrimSpace(e.Notice) != "" {
			return acp.Event{Notice: e.Notice}, true
		}
	case *agentv1.WatchResponse_Noted:
		switch text := e.Noted.GetText(); {
		case e.Noted.GetKind() == agentv1.NoticeKind_NOTICE_KIND_FAILED:
			return acp.Event{Failure: text}, true
		case strings.TrimSpace(text) != "":
			return acp.Event{Notice: text}, true
		}
	case *agentv1.WatchResponse_Stopped:
		// The editor ends the prompt on a stop, and also says why when icebath stopped the reply by stopping itself.
		stopped := acp.Event{Stopped: true}
		if haltedByIcebath(e.Stopped.GetCause()) {
			stopped.Notice = e.Stopped.GetNotice()
		}
		return stopped, true
	case *agentv1.WatchResponse_State:
		return acp.Event{State: &acp.State{Used: e.State.GetContextUsed(), Window: e.State.GetContextMax(), Cost: e.State.GetCost()}}, true
	case *agentv1.WatchResponse_Title:
		return acp.Event{Title: e.Title}, strings.TrimSpace(e.Title) != ""
	}
	return acp.Event{}, false
}

// editorApprovals converts pending WatchResponse approvals into ACP format.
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

// editorQuestions converts unanswered questions in set into ACP format, or nil if all are answered.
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
