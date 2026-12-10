package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	approvalsconfig "github.com/nickheyer/icebath/v2/internal/approvals/config"
	"github.com/nickheyer/icebath/v2/internal/checkpoints"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/models"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Shows the session's title, or sets one the user chose
func (a *Agent) Title(id, title string) (string, error) {
	store, err := a.store()
	if err != nil {
		return "", err
	}
	if title = strings.TrimSpace(title); title != "" {
		cleaned, err := sessions.SanitizeTitle(title)
		if err != nil {
			return "", err
		}
		if cleaned == "" {
			return "", errors.New("That title has no displayable characters. Use letters, digits or punctuation.")
		}
		stored, err := store.SetTitle(a.ctx, id, cleaned, sessions.TitleUser)
		if err != nil {
			return "", err
		}
		if r, err := a.run(id); err == nil {
			a.titled(r, stored)
		}
		return "This session is now titled “" + stored + "”.", nil
	}
	session, err := store.Get(a.ctx, id)
	if err != nil {
		return "", err
	}
	if session.GetTitle() == "" {
		return "This session has no title yet. Give it one with /title followed by the title.", nil
	}
	return "This session is titled “" + session.GetTitle() + "”.", nil
}

// Sends the last message the user sent again, the replies to it taken back, as a message of whoever asked for it
func (a *Agent) Retry(ctx context.Context, id string) error {
	r, err := a.run(id)
	if err != nil {
		return err
	}
	r.mu.Lock()
	busy := r.busy
	r.mu.Unlock()
	if busy {
		return errors.New(replyRunning)
	}
	history, sent, err := a.sent(r)
	if err != nil {
		return err
	}
	if len(sent) == 0 {
		return errNothingToRetry
	}
	last := sent[len(sent)-1]
	rewound, err := a.takeBack(r, history, len(sent)-1, last.GetId(), true)
	if err != nil {
		return err
	}
	// A summary carrier is sent again as the turn it carries, without the handoff the rewind kept for the model, and a message a
	// pre_llm_call hook withheld as what the user typed, never its stand-in text
	if contexts.IsSummary(last) || last.GetWithheld() != "" {
		last = rewound.Live
	}
	r.mu.Lock()
	principal := a.principalOf(r)
	r.mu.Unlock()
	// The message sent again is the turn of whoever sent /retry, as a message a command queues for its sender is
	by, _ := ctx.Value(sentByKey{}).(sentBy)
	// The message is admitted before it queues, outside the run's lock, as a message the user sends is: a refusal of the admission ledger
	// reaches the user, and a message the store could not record queues all the same and runs without its row
	admission, err := a.admitNow(r, principal, "", last.GetText(), nil, nil, byline{author: by.author})
	switch {
	case err != nil && refusedFor(err):
		r.ledger.forget(admission)
		return a.turnRefusal(a.ctx, r, err)
	case err != nil:
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not record the message sent to the session")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// The message sent again was sent before anything that waits, so it goes first, and what was held behind it goes after it
	again := resent(last).admitted(admission)
	again.seq = r.next()
	again.author, again.asker, again.viewer = by.author, by.asker, by.window && len(r.life.clients) > 0
	r.queue = slices.Insert(r.queue, 0, again)
	r.release()
	r.publishQueue()
	return a.kick(r)
}

// A message the user sent as it is sent again: the text the model was sent, without the note of skill changes the turn adds again if it is
// still news, shown as the user typed it
func resent(message *sessionsv1.Message) queued {
	text := skills.Unnoted(cmp.Or(message.GetSent(), message.GetText()))
	if text == message.GetText() {
		return queued{text: text}
	}
	return queued{text: text, display: message.GetText()}
}

// Refusal of /retry in a session with no message of the user's
var errNothingToRetry = errors.New("You haven't sent a message in this session yet, so there is nothing to send again.")

// Refusal of a command that needs the session idle
const replyRunning = "A reply is still running. Stop it first, then try again."

// Takes back the last messages the user sent and the replies to them: the line naming the files the undone turns changed, which /rollback
// restores, empty when they changed none or snapshots don't serve the session
func (a *Agent) Undo(id string, count int) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	since, err := a.rewind(r, count)
	if err != nil {
		return "", err
	}
	return a.undoHint(r, since), nil
}

// Takes back the count's last messages the user sent and everything after the earliest of them, called outside the run's lock: when the
// undone span began, the time of that message or of the newest message kept when that is later
func (a *Agent) rewind(r *run, count int) (time.Time, error) {
	r.mu.Lock()
	busy := r.busy
	r.mu.Unlock()
	if busy {
		return time.Time{}, errors.New(replyRunning)
	}
	history, sent, err := a.sent(r)
	if err != nil {
		return time.Time{}, err
	}
	switch {
	case len(sent) == 0:
		return time.Time{}, errors.New("You haven't sent a message in this session yet, so there is nothing to take back.")
	case count > len(sent):
		return time.Time{}, fmt.Errorf("This session only has %s from you to undo.", strs.Count(len(sent), "message"))
	}
	target := sent[len(sent)-count]
	since := a.spanStart(r, target)
	if _, err := a.takeBack(r, history, len(sent)-count, target.GetId(), false); err != nil {
		return time.Time{}, err
	}
	return since, nil
}

// When a span of the session undone from the message began: the message's time, or the newest time of the messages before it when that
// is later, summaries left out. Zero when none is known
func (a *Agent) spanStart(r *run, target *sessionsv1.Message) time.Time {
	var since time.Time
	if target.GetTime() != nil {
		since = target.GetTime().AsTime()
	}
	store, err := a.store()
	if err != nil {
		return since
	}
	messages, err := store.Messages(a.ctx, r.sessionID(), sessions.Model)
	if err != nil {
		return since
	}
	for _, m := range messages {
		if m.GetId() >= target.GetId() || m.GetSummary() || m.GetTime() == nil {
			continue
		}
		since = laterOf(since, m.GetTime().AsTime())
	}
	return since
}

// Line naming the files of the session's project that changed since the span began, from the snapshot it began from, pointing at
// /rollback. Empty when none did or snapshots don't serve the session
func (a *Agent) undoHint(r *run, since time.Time) string {
	if since.IsZero() {
		return ""
	}
	store, err := a.store()
	if err != nil {
		return ""
	}
	session, err := store.Get(a.ctx, r.sessionID())
	if err != nil {
		return ""
	}
	scope := checkpoints.For(a.settings(r), session.GetDirectory(), a.terminal)
	if scope.Refusal != "" {
		return ""
	}
	files := scope.Changed(scope.Directory, since)
	if len(files) == 0 {
		return ""
	}
	return "Your files keep the changes those replies made: " + strs.And(files) + ". To undo them, type /rollback and restore a checkpoint."
}

// The messages of the session that the model sees and, oldest first, the user turns among them, read outside the run's lock: the turns
// the store's rewind counts, a summary carrier among them when it carries a turn the user sent, so an ordinal of these names the turn
// RewindTurn takes back
func (a *Agent) sent(r *run) (history, sent []*sessionsv1.Message, err error) {
	store, err := a.store()
	if err != nil {
		return nil, nil, err
	}
	id := r.sessionID()
	history, err = store.Messages(a.ctx, id, sessions.Model)
	if err != nil {
		return nil, nil, err
	}
	plan, err := store.PlanRewind(a.ctx, id, 0, sessions.RewindAsk{Warm: history})
	switch {
	case errors.Is(err, sessions.ErrRewindTarget):
		return history, nil, nil
	case err != nil:
		return nil, nil, err
	}
	byID := make(map[int64]*sessionsv1.Message, len(history))
	for _, m := range history {
		byID[m.GetId()] = m
	}
	sent = make([]*sessionsv1.Message, 0, len(plan.Users))
	for _, place := range plan.Users {
		m := byID[plan.Active[place]]
		if m == nil {
			return nil, nil, &fault.RewindRefused{Session: id, Reason: fault.RewindHistoryChanged}
		}
		sent = append(sent, m)
	}
	return history, sent, nil
}

// Takes back the user turn at the ordinal of the turns sent counts, the row target, and everything after it, telling the watchers how
// many of the shown messages are kept, called outside the run's lock. The store rewinds in one write that holds the history the run read
// and keeps the handoff of a summary carrier for the model, so the turn goes and the summary stays together or not at all, and a history
// changed since it was read refuses. With retry the turn must be one that can be sent again. It returns what the rewind did
func (a *Agent) takeBack(r *run, history []*sessionsv1.Message, ordinal int, target int64, retry bool) (sessions.TurnRewind, error) {
	store, err := a.store()
	if err != nil {
		return sessions.TurnRewind{}, err
	}
	r.writing.Lock()
	defer r.writing.Unlock()
	rewound, err := store.RewindTurn(a.ctx, r.sessionID(), ordinal, sessions.RewindAsk{Warm: history, Retryable: retry})
	if err != nil {
		return sessions.TurnRewind{}, err
	}
	keep, err := store.Shown(a.ctx, r.sessionID())
	if err != nil {
		return sessions.TurnRewind{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.forget(target - 1)
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Rewind{Rewind: &agentv1.Rewind{Messages: uint32(keep)}}})
	return rewound, nil
}

// Answers the session's approval prompts yes, the oldest, the one named or all of them, giving how many were answered
func (a *Agent) Approve(id string, answer approvals.Answer) (int, error) {
	if _, err := a.run(id); err != nil {
		return 0, err
	}
	count := a.approvals.Resolve(id, answer)
	if count == 0 {
		return 0, errors.New("No command is waiting for your approval.")
	}
	return count, nil
}

// Deny answers the session's approval prompts no, with the full reason the user gave for the agent to read.
func (a *Agent) Deny(id string, answer approvals.Answer) (int, error) {
	if _, err := a.run(id); err != nil {
		return 0, err
	}
	answer.Choice = approvals.Deny
	answer.Reason = strings.TrimSpace(answer.Reason)
	count := a.approvals.Resolve(id, answer)
	if count == 0 {
		return 0, errors.New("No command is waiting for your answer.")
	}
	return count, nil
}

// ApproveCard answers the approval prompt with the card's choice when may allows the answer under the prompt's authority.
func (a *Agent) ApproveCard(id string, answer approvals.Answer, may func(approvals.Authority) bool) (int, error) {
	if _, err := a.run(id); err != nil {
		return 0, err
	}
	if approvals.Canonical(answer.Choice) == approvals.Deny {
		answer.Choice = approvals.Deny
		answer.Reason = strings.TrimSpace(answer.Reason)
	}
	count := a.approvals.ResolveCard(id, answer, may)
	if count == 0 {
		if answer.Choice == approvals.Deny {
			return 0, errors.New("No command is waiting for your answer.")
		}
		return 0, errors.New("No command is waiting for your approval.")
	}
	return count, nil
}

// Flips Skip approvals in this session for the session, through the one function of that switch, with the note it gives
func (a *Agent) Yolo(id string) (string, error) {
	if _, err := a.run(id); err != nil {
		return "", err
	}
	return a.approvals.Skip(id, !a.approvals.Skips(id))
}

// Tells the watchers of a session this process holds how it stands once whether it skips approvals changed, whichever way that was
func (a *Agent) skipped(id string) {
	a.mu.Lock()
	r := a.runs[id]
	a.mu.Unlock()
	if r != nil {
		a.changed(r)
	}
}

// Asks before a slash command that deletes or resets something: whether to go ahead, and what to add to its reply
func (a *Agent) Confirm(ctx context.Context, id, command, detail string) (bool, string, error) {
	r, err := a.run(id)
	if err != nil {
		return false, "", err
	}
	store, err := a.store()
	if err != nil {
		return false, "", err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return false, "", err
	}
	r.mu.Lock()
	asker, viewer := r.asker, r.viewer
	r.mu.Unlock()
	ok, note := a.approvals.Confirm(ctx, approvals.Context{Session: id, Config: a.settings(r), Source: surfaceOf(session), Asker: asker,
		Viewer: viewer}, command, detail)
	return ok, note, nil
}

// What /reasoning alone says outside this app: the effort of the session and what can be chosen
func (a *Agent) EffortNow(id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	said := "Reasoning effort is " + a.shownEffort(r)
	if a.ownEffort(r) != "" {
		said += " (" + a.effortSaid(r) + ")"
	}
	return said + " in this session. You can choose " + efforts() + ", or reset to use the default for new sessions. With --model, the effort " +
		"is set for this model in every session.", nil
}

// What /busy alone says outside this app: what enter does while the agent works in the session
func (a *Agent) BusyNow(id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	return "Enter while busy is " + a.shownBusy(r) + " in this session.", nil
}

// What /model alone says outside this app: the model in effect for the session and the models its provider offers
func (a *Agent) ModelNow(ctx context.Context, id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	instance, route, err := a.routeBy(r, a.settings(r), a.viewing(r))
	if err != nil {
		return "", err
	}
	var out strings.Builder
	switch level := a.ownEffort(r); {
	case route.Model == "":
		fmt.Fprintf(&out, "No model is set for %s in this session.", a.providerTitle(a.settings(r), route.Provider))
	case level != "":
		fmt.Fprintf(&out, "This session uses `%s` · %s, with %s reasoning effort.", a.shownRoute(r, instance, route),
			a.providerTitle(a.settings(r), route.Provider), strings.ToLower(a.shownEffort(r)))
	default:
		fmt.Fprintf(&out, "This session uses `%s` · %s.", a.shownRoute(r, instance, route), a.providerTitle(a.settings(r), route.Provider))
	}
	out.WriteString(a.modelInfo(ctx, a.settings(r), route))
	if ids := a.models.Host().Catalog(ctx, a.settings(r), route, false).IDs; len(ids) > 0 {
		out.WriteString("\n\n**Models you can pick**\n\n")
		for _, id := range ids {
			fmt.Fprintf(&out, "- `%s`\n", id)
		}
	}
	return out.String(), nil
}

// What the provider the switch lands on, the one named or the session's own, makes of the model it names. Taken when the switch can't be
// routed yet, which the switch itself then says
func (a *Agent) checkModel(ctx context.Context, r *run, name, model string) models.Verdict {
	settings := a.settings(r)
	instance, ok := a.provider(settings, name)
	if name == "" {
		var err error
		instance, _, err = a.routeBy(r, settings, a.viewing(r))
		ok = err == nil
	}
	if !ok {
		return models.Verdict{Accepted: true}
	}
	route, err := a.viewing(r).Route(instance, model)
	if err != nil {
		return models.Verdict{Accepted: true}
	}
	return a.models.Host().Validate(ctx, settings, route)
}

// Model of a route of the session as a user reads it, as the settings it was read from write it: the model the session holds to, or a
// subagent's fixed one, as it is. Otherwise the one its settings name, a shortcut's as the shortcut writes it, otherwise the default of its
// provider
func (a *Agent) shownRoute(r *run, instance provider.Instance, route provider.Route) string {
	r.mu.Lock()
	own, c := r.model, r.child
	r.mu.Unlock()
	if own != "" || c != nil && c.place.fixed != nil || instance.ID != route.Provider {
		return route.Model
	}
	return shownModel(a.settings(r), instance, agentconfig.Model, route.Model)
}

// Model of a fallback route as the fallback models of the settings write it, every ${NAME} kept. As it is when none of them names it
func (a *Agent) shownFallback(settings *config.Config, route provider.Route) string {
	resolver := a.resolver()
	for _, item := range settings.Items(agentconfig.Fallbacks) {
		for _, entry := range item.Used {
			id, model := resolver.Split(settings, entry)
			if id != route.Provider || model != route.Model {
				continue
			}
			// The item names the model alone where it reads as that one entry, and as written a reference to several names none
			if _, as, cut := strings.Cut(strings.TrimSpace(item.Written), ":"); cut && len(item.Used) == 1 {
				return strings.TrimSpace(as)
			}
		}
	}
	return route.Model
}

func (a *Agent) Status(id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	store, err := a.store()
	if err != nil {
		return "", err
	}
	session, err := store.Get(a.ctx, id)
	if err != nil {
		return "", err
	}
	messages, err := store.Messages(a.ctx, id, sessions.Model)
	if err != nil {
		return "", err
	}
	instance, route, routeErr := a.routeBy(r, a.settings(r), a.viewing(r))
	r.mu.Lock()
	busy, waiting := r.busy, len(r.queue)
	r.mu.Unlock()
	var out strings.Builder
	fmt.Fprintf(&out, "- **Session** `%s`\n", session.GetId())
	if title := session.GetTitle(); title != "" {
		fmt.Fprintf(&out, "- **Title** %s\n", title)
	}
	fmt.Fprintf(&out, "- **Folder** `%s`\n", session.GetDirectory())
	if a.projects != nil {
		if project, ok := a.projects.Of(session.GetDirectory()); ok {
			fmt.Fprintf(&out, "- **Project** %s (`%s`)\n", project.Title(), project.Slug)
		}
	}
	switch {
	case routeErr != nil:
		fmt.Fprintf(&out, "- **Model** %s\n", routeErr)
	case route.Model == "":
		fmt.Fprintf(&out, "- **Model** Not set for %s\n", a.providerTitle(a.settings(r), route.Provider))
	default:
		fmt.Fprintf(&out, "- **Model** `%s` · %s\n", a.shownRoute(r, instance, route), a.providerTitle(a.settings(r), route.Provider))
	}
	if effort := a.ownEffort(r); effort != "" {
		fmt.Fprintf(&out, "- **Reasoning effort** %s, %s\n", a.shownEffort(r), a.effortSaid(r))
	}
	r.mu.Lock()
	var active, primary provider.Route
	if f := r.failover; f != nil {
		active, primary = f.active, f.primary
	}
	r.mu.Unlock()
	if active.Model != "" {
		settings := a.settings(r)
		fmt.Fprintf(&out, "- **Fallback** `%s` · %s, while `%s` · %s can't be used\n", a.shownFallback(settings, active),
			a.providerTitle(settings, active.Provider), a.shownRoute(r, instance, primary), a.providerTitle(settings, primary.Provider))
	}
	fmt.Fprintf(&out, "- **Messages** %s\n", strs.Number(float64(len(messages))))
	out.WriteString(a.usageLines(r, session))
	if a.contexts != nil {
		out.WriteString(a.contextLines(r))
	}
	settings := a.settings(r)
	fmt.Fprintf(&out, "- **Approvals** %s\n", approvals.ModeShown(settings))
	if a.approvals.Skips(id) {
		fmt.Fprintf(&out, "- **%s** On\n", approvalsconfig.SkipTitle)
	}
	if waiting := len(a.approvals.Pending(id)); waiting > 0 {
		fmt.Fprintf(&out, "- **Waiting for approval** %s\n", strs.Count(waiting, "command"))
	}
	if mixture := a.mixtureOf(r); mixture != "" {
		fmt.Fprintf(&out, "- **Mixture** %s\n", mixture)
	}
	if g := goalOf(session); g.held() {
		fmt.Fprintf(&out, "- **Goal** %s, %s: %s\n", strs.Capital(g.Status), goalMeta(g), strs.Line(g.Goal))
	}
	if busy {
		fmt.Fprintf(&out, "- **Replying** Yes, %s queued\n", strs.Count(waiting, "message"))
	}
	if why := a.paused(r); why != "" {
		fmt.Fprintf(&out, "- **Emergency stop** %s\n", why)
	}
	return out.String(), nil
}

// /approvals as the server runs it, for chat apps and icebath chat: alone it says When to ask and how the session stands against it. A mode
// is the shortcut to When to ask, and with --session, or --session alone, to Skip approvals in this session. Each goes through the one function
// of its control and answers with its note
func (a *Agent) Approvals(id, argument string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	mode, chat := "", false
	for _, word := range strings.Fields(strings.ToLower(argument)) {
		switch word {
		case "--session":
			chat = true
		case approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off:
			mode = word
		default:
			return "", errors.New("Usage: /approvals [manual|smart|off] [--session]")
		}
	}
	switch {
	case chat && mode == "":
		return a.approvals.Skip(id, !a.approvals.Skips(id))
	case chat:
		return a.approvals.Skip(id, mode == approvalsconfig.Off)
	case mode == "":
		return a.approvals.Standing(a.settings(r), id), nil
	}
	note, err := a.approvals.SetMode(a.config.In(r.profileName()), mode)
	if err != nil {
		return "", err
	}
	// What the session was started with wins in it over the profile's mode
	if own := approvals.Mode(a.settings(r)); own != mode && a.approvals.Winning(a.settings(r)) == "" {
		note += " This session started with Mode set to " + approvals.ModeShown(a.settings(r)) + ", which wins in it."
	}
	return note, nil
}

// Shows the profile the session runs on, or runs it on another from now on. The provider, model and effort it picked and the accounts it
// was held to are forgotten, since they were those of the profile it ran on
func (a *Agent) Profile(id, name string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	current, busy := r.profile, r.busy
	r.mu.Unlock()
	if name = strings.ToLower(strings.TrimSpace(name)); name == "" {
		dir := a.config.ProfileDir(current)
		return fmt.Sprintf("This session runs on the profile %s, kept in %s. Type /profile and a name to switch it to another.",
			profile.Label(current, profile.ReadMeta(dir).DisplayName), fsx.Tilde(dir)), nil
	}
	switch {
	case name == current:
		return "This session already runs on the profile " + name + ".", nil
	case !a.config.Exists(name):
		return "", a.noProfile(id, name, current)
	case busy:
		return "", errors.New("Wait for the reply to finish, or stop it, before switching profiles.")
	}
	store, err := a.store()
	if err != nil {
		return "", err
	}
	if err := store.Move(a.ctx, id, name); err != nil {
		return "", err
	}
	r.mu.Lock()
	r.profile, r.provider, r.model, r.effort = name, "", "", ""
	r.mu.Unlock()
	// What it held of its own named the providers of the profile it ran on, and the accounts of theirs it was held to
	dropped := map[string]any{agentconfig.Provider: nil, agentconfig.Model: nil, agentconfig.ReasoningEffort: nil}
	for key := range r.own() {
		if strings.HasPrefix(key, providerconfig.Key+".") {
			dropped[key] = nil
		}
	}
	if err := a.keepOwn(a.ctx, r, dropped); err != nil {
		return "", err
	}
	return "This session runs on the profile " + name + " from now on.", nil
}

// Refusal of /profile with a name no profile has, listing those the session can move to. With none other, outside this app it names the
// command that makes one
func (a *Agent) noProfile(id, name, current string) error {
	names, err := profile.Names(a.config)
	if err != nil {
		return err
	}
	others := slices.DeleteFunc(names, func(other string) bool { return other == current })
	if len(others) > 0 {
		return fmt.Errorf("There is no profile named %s. You can choose %s.", name, strs.Or(others))
	}
	refusal := fmt.Sprintf("There is no profile named %s, and %s is the only one.", name, current)
	if store, err := a.store(); err == nil {
		if session, err := store.Get(a.ctx, id); err == nil && platformOf(session) != "tui" {
			refusal += " Make it in /profiles."
		}
	}
	return errors.New(refusal)
}
