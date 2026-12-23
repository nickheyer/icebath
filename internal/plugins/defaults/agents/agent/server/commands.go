package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/pasted"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Title returns or updates the session's title.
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
		return "This session has no title yet. Set a title with /title followed by the title.", nil
	}
	return "This session is titled “" + session.GetTitle() + "”.", nil
}

// Retry rewinds the last user message and its replies, then re-enqueues that message for the caller.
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
	// Re-send summary carriers as the original user turn without rewind handoff text, and withheld messages using raw user text.
	if contexts.IsSummary(last) || last.GetWithheld() != "" {
		last = rewound.Live
	}
	r.mu.Lock()
	principal := a.principalOf(r)
	r.mu.Unlock()
	// This attributes the retried turn to the /retry caller.
	by, _ := ctx.Value(sentByKey{}).(sentBy)
	// The message is admitted outside r.mu before queuing. Admission refusals return to the user, while store failures log and queue without a ledger row.
	admission, err := a.admitNow(r, principal, "", last.GetText(), nil, nil, byline{author: by.author})
	switch {
	case err != nil && refusedFor(err):
		r.ledger.forget(admission)
		return a.turnRefusal(a.ctx, r, err)
	case err != nil:
		log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to record session message")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	// This inserts the retried message ahead of any queued messages.
	again := resent(last).admitted(admission)
	again.seq = r.next()
	again.author, again.asker, again.viewer = by.author, by.asker, by.window && len(r.life.clients) > 0
	// A window that does not handle approvals cannot answer an approval prompt (greeting.go).
	again.viewer = again.viewer && a.answerable(r, server.RequestApproval)
	r.queue = slices.Insert(r.queue, 0, again)
	r.release()
	r.publishQueue()
	return a.kick(r)
}

// resent strips dynamic skill-change notes from a retried message while preserving its display text.
func resent(message *sessionsv1.Message) queued {
	text := skills.Unnoted(cmp.Or(message.GetSent(), message.GetText()))
	if text == message.GetText() {
		return queued{text: text}
	}
	return queued{text: text, display: message.GetText()}
}

// errNothingToRetry is returned when /retry is called on a session with no user messages.
var errNothingToRetry = errors.New("You haven't sent a message in this session yet, so there is nothing to retry.")

// replyRunning is returned by commands that require an idle session.
const replyRunning = "A reply is still running. Stop it first, then try again."

// Undo rewinds the last count user turns and returns a /rollback hint if snapshots track changed files.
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

// Undoable returns why the last count user turns of session id cannot be undone now, or nil when they can: a reply still runs, no
// message was sent yet, or fewer than count were. It changes nothing, so /undo asks for its confirmation only when there is something
// to undo.
func (a *Agent) Undoable(id string, count int) error {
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
	_, sent, err := a.sent(r)
	if err != nil {
		return err
	}
	return undoable(len(sent), count)
}

// undoable returns why count user turns of a session that sent sent messages cannot be undone, or nil when they can.
func undoable(sent, count int) error {
	switch {
	case sent == 0:
		return errors.New("You haven't sent a message in this session yet, so there is nothing to undo.")
	case count > sent:
		return fmt.Errorf("This session only has %s to undo.", strs.Count(sent, "message"))
	}
	return nil
}

// rewind rewinds the last count user turns (outside r.mu) and returns the rewound span's start timestamp.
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
	if err := undoable(len(sent), count); err != nil {
		return time.Time{}, err
	}
	target := sent[len(sent)-count]
	since := a.spanStart(r, target)
	if _, err := a.takeBack(r, history, len(sent)-count, target.GetId(), false); err != nil {
		return time.Time{}, err
	}
	return since, nil
}

// spanStart returns the start time of the rewound span (the target time or latest prior non-summary message time).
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

// undoHint returns a /rollback hint listing files modified since since, or "" if unavailable or unchanged.
func (a *Agent) undoHint(r *run, since time.Time) string {
	return a.undoFiles(r, since).GetText()
}

// undoFiles returns the files the replies from since onward changed with the line that points at /rollback, or nil when checkpoints
// are off or refused for the session's folder, the span is unknown, or nothing changed.
func (a *Agent) undoFiles(r *run, since time.Time) *agentv1.UndoHint {
	if since.IsZero() {
		return nil
	}
	store, err := a.store()
	if err != nil {
		return nil
	}
	session, err := store.Get(a.ctx, r.sessionID())
	if err != nil {
		return nil
	}
	scope := checkpoints.For(a.settings(r), session.GetDirectory(), a.terminal)
	if scope.Refusal != "" {
		return nil
	}
	files := scope.Changed(scope.Directory, since)
	if len(files) == 0 {
		return nil
	}
	named := strs.And(files)
	if len(files) > undoNamed {
		named = strings.Join(files[:undoNamed], ", ") + ", and " + strs.Count(len(files)-undoNamed, "more file")
	}
	return &agentv1.UndoHint{Files: files,
		Text: "Your files still have the changes from those replies: " + named + ". Run /rollback to restore a checkpoint."}
}

// undoNamed is how many changed files the undo hint names before it counts the rest.
const undoNamed = 8

// sent returns the model-visible history and the active user turns eligible for rewind (outside r.mu).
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

// takeBack atomically rewinds the turn at ordinal, forgets cached state past target, and notifies watchers about the updated message count.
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
	// A message an outage holds belongs to the span taken back, so it must not land after it (outage.go).
	a.forgetHeld(r)
	keep, err := store.Shown(a.ctx, r.sessionID())
	if err != nil {
		return sessions.TurnRewind{}, err
	}
	// The turn taken back may have written the task list, so it is read again for the watchers (shown.go).
	listed, read := a.todosStored(a.ctx, store, r.sessionID())
	r.mu.Lock()
	defer r.mu.Unlock()
	r.forget(target - 1)
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Rewind{Rewind: &agentv1.Rewind{Messages: uint32(keep)}}})
	r.relist(listed, read)
	return rewound, nil
}

// errAbsentAnswer rejects approvals triggered by unattended runs (scheduled or relayed), which cannot answer interactive prompts.
var errAbsentAnswer = errors.New("A scheduled or relayed run cannot answer an approval prompt. Answer this prompt in the chat it was asked in.")

// errMemberAnswer rejects approvals routed through the agent's /approve command by non-admin chat members.
var errMemberAnswer = errors.New("Only a chat admin can approve via another command. Answer this prompt with its buttons, or " +
	"type /approve yourself.")

// Approve resolves one or all pending approval prompts. Interactive clients and chat-app button checks call it without command
// restrictions. A scheduled or relayed run answers no prompt, whatever the answer, so it is refused first. A non-admin chat member is
// refused next. An answer that allows a command for the whole session or for good lowers a protection: a guarded sender is held back
// (heldBack), and a ticketed connection is held to the grant ApprovalsService.Allow holds. Which answers lower one depends on the
// words of the answer and the absent sender comes first, so these checks stay here and are no rule of /approve.
func (a *Agent) Approve(ctx context.Context, id string, answer approvals.Answer) (int, error) {
	r, err := a.run(id)
	if err != nil {
		return 0, err
	}
	switch {
	case absentSender(ctx):
		return 0, errAbsentAnswer
	case chatMember(ctx):
		return 0, errMemberAnswer
	case approvals.Canonical(answer.Choice) != approvals.Once:
		if err := heldBack(ctx); err != nil {
			return 0, err
		}
		if err := server.Demand(ctx, server.CanLower, "/approve "+approvals.Canonical(answer.Choice)); err != nil {
			return 0, err
		}
	}
	count := a.approvals.Resolve(r.sessionID(), answer)
	if count == 0 {
		return 0, errors.New("No command is waiting for your approval.")
	}
	return count, nil
}

// Deny rejects one or all pending approval prompts with the trimmed reason.
func (a *Agent) Deny(id string, answer approvals.Answer) (int, error) {
	r, err := a.run(id)
	if err != nil {
		return 0, err
	}
	answer.Choice = approvals.Deny
	answer.Reason = strings.TrimSpace(answer.Reason)
	count := a.approvals.Resolve(r.sessionID(), answer)
	if count == 0 {
		return 0, errors.New("No command is waiting for your answer.")
	}
	return count, nil
}

// ApproveCard answers the approval prompt with the card's choice when may allows the answer under the prompt's authority.
func (a *Agent) ApproveCard(id string, answer approvals.Answer, may func(approvals.Authority) bool) (int, error) {
	r, err := a.run(id)
	if err != nil {
		return 0, err
	}
	if approvals.Canonical(answer.Choice) == approvals.Deny {
		answer.Choice = approvals.Deny
		answer.Reason = strings.TrimSpace(answer.Reason)
	}
	count := a.approvals.ResolveCard(r.sessionID(), answer, may)
	if count == 0 {
		if answer.Choice == approvals.Deny {
			return 0, errors.New("No command is waiting for your answer.")
		}
		return 0, errors.New("No command is waiting for your approval.")
	}
	return count, nil
}

// AnswerCards answers the chat approval prompts ids names with answer when may allows every one of them, or none of them, and returns
// the IDs it answered.
func (a *Agent) AnswerCards(id string, ids []string, answer approvals.Answer, may func(string, approvals.Authority) bool) ([]string, error) {
	r, err := a.run(id)
	if err != nil {
		return nil, err
	}
	if approvals.Canonical(answer.Choice) == approvals.Deny {
		answer.Choice, answer.Reason = approvals.Deny, strings.TrimSpace(answer.Reason)
	}
	resolved, allowed := a.approvals.ResolveCards(r.sessionID(), ids, answer, may)
	switch {
	case !allowed:
		return nil, errors.New("You cannot answer every one of these prompts, so none was answered.")
	case len(resolved) == 0 && answer.Choice == approvals.Deny:
		return nil, errors.New("No command is waiting for your answer.")
	case len(resolved) == 0:
		return nil, errors.New("No command is waiting for your approval.")
	}
	return resolved, nil
}

// AnswerCards answers several chat approval prompts at once, all of them or none, as a typed /approve all or /deny all does.
func (c Chats) AnswerCards(_ context.Context, session string, ids []string, answer approvals.Answer,
	may func(string, approvals.Authority) bool) ([]string, error) {
	return c.Agent.AnswerCards(session, ids, answer, may)
}

// Yolo toggles session-wide approval skipping and returns its status message. Turning approvals off is refused to a chat sender who
// may not lower a protection of the whole session, and holds a ticketed connection to the grant ApprovalsService.Skip holds. Turning
// them back on never is. Which way the toggle goes depends on the session, so this check stays here and is no rule of the command.
func (a *Agent) Yolo(ctx context.Context, id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	id = r.sessionID()
	settings := a.settings(r)
	skip := !a.approvals.Skipping(settings, id)
	if skip {
		if err := heldBack(ctx); err != nil {
			return "", err
		}
		if err := server.Demand(ctx, server.CanLower, "/yolo"); err != nil {
			return "", err
		}
	}
	return a.approvals.Skip(settings, id, skip)
}

// scheduledGuard rejects protection-relaxing commands that a run scheduled from a chat, or a message another bot relayed, sends.
const scheduledGuard = "A scheduled run or a relayed message cannot lower this session's protections. Send the command yourself from " +
	"your icebath client, or in the chat as one of its command admins."

// heldBack rejects session-wide protection reductions when ctx carries a sender guard (tools.GuardOf). While chat gateways
// block these commands on arrival, this check enforces the same rule through every path (quick commands, pre_command rewrites,
// and scheduled loop wakeups).
func heldBack(ctx context.Context) error {
	if why := tools.GuardOf(ctx); why != "" {
		return errors.New(why)
	}
	return nil
}

// errGateAdmins rejects goal gates requested by non-admin chat users since gates execute shell commands without approval.
var errGateAdmins = errors.New("Only command admins can add a goal gate here, because a gate runs a shell command.")

// gateAdmits rejects goal gates from non-admin chat members (errGateAdmins) or guarded senders (heldBack), because gates run
// commands automatically at every turn boundary without prompting.
func gateAdmits(ctx context.Context) error {
	if chatMember(ctx) {
		return errGateAdmins
	}
	return heldBack(ctx)
}

// chatMember reports whether ctx belongs to a non-admin chat user.
func chatMember(ctx context.Context) bool {
	by, _ := ctx.Value(sentByKey{}).(sentBy)
	return by.stand.chat && !by.stand.admin
}

// skipped notifies watchers when approval-skipping changes for a locally owned session.
func (a *Agent) skipped(id string) {
	a.mu.Lock()
	r := a.runs[id]
	a.mu.Unlock()
	if r != nil {
		a.changed(r)
	}
}

// Confirm prompts for user confirmation before destructive slash commands.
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
	// A command sent as a single query asks nothing: its prompts run under the flags it was sent with (finite.go).
	by, _ := ctx.Value(sentByKey{}).(sentBy)
	c := approvals.Context{Session: id, Config: a.settings(r), Source: surfaceOf(session), Asker: asker, Viewer: viewer,
		Viewing: func() bool { return a.viewed(r) }, Finite: by.finite, Launched: by.launched}
	// A client's command whose confirmation nobody could answer is cancelled at once, never left to wait out the approval timeout: no
	// client that answers approval prompts shows the session.
	if approvals.Confirms(c.Config) && by.window && !by.finite && !a.viewed(r) {
		return false, "Cancelled /" + command + ". No open client shows this session and answers approval prompts, so nothing was " +
			"changed. Open the session in your icebath client and send /" + command + " again.", nil
	}
	ok, note := a.approvals.Confirm(ctx, c, command, detail)
	return ok, note, nil
}

// EffortNow formats the session's current reasoning effort and available options for /reasoning.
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

// BusyNow formats the session's busy-input mode for /busy.
func (a *Agent) BusyNow(id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	return "Messages while busy is " + a.shownBusy(r) + " in this session.", nil
}

// ModelNow formats the active model, metadata, and available catalog IDs for /model.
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

// checkModel validates model on the target provider, accepting it if the route cannot be resolved yet.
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

// shownRoute returns the display model string for the session, preserving configured aliases and subagent pins.
func (a *Agent) shownRoute(r *run, instance provider.Instance, route provider.Route) string {
	r.mu.Lock()
	own, c := r.model, r.child
	r.mu.Unlock()
	if own != "" || c != nil && c.place.fixed != nil || instance.ID != route.Provider {
		return route.Model
	}
	return shownModel(a.settings(r), instance, agentconfig.Model, route.Model)
}

// shownFallback returns the configured fallback entry string (preserving ${VAR} references), or route.Model.
func (a *Agent) shownFallback(settings *config.Config, route provider.Route) string {
	resolver := a.resolver()
	for _, item := range settings.Items(agentconfig.Fallbacks) {
		for _, entry := range item.Used {
			id, model := resolver.Split(settings, entry)
			if id != route.Provider || model != route.Model {
				continue
			}
			// Only use the written suffix when the item expands to a single fallback entry.
			if _, as, cut := strings.Cut(strings.TrimSpace(item.Written), ":"); cut && len(item.Used) == 1 {
				return strings.TrimSpace(as)
			}
		}
	}
	return route.Model
}

// Status handles /status. local is false for a chat sender, who is not shown the session's folder or project on the host, which
// upstream's chat /status never names. It only reads the session, so a session nobody runs here is read as stored (readRun).
func (a *Agent) Status(id string, local bool) (string, error) {
	r, err := a.readRun(a.ctx, id)
	if err != nil {
		return "", err
	}
	id = r.sessionID()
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
	if local {
		fmt.Fprintf(&out, "- **Folder** `%s`\n", session.GetDirectory())
	}
	if a.projects != nil && local {
		if project, ok := a.projects.Of(session.GetDirectory()); ok {
			fmt.Fprintf(&out, "- **Project** %s (`%s`)\n", project.Name, project.Slug)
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
		fmt.Fprintf(&out, "- **Fallback** `%s` · %s (while `%s` · %s is unavailable)\n", a.shownFallback(settings, active),
			a.providerTitle(settings, active.Provider), a.shownRoute(r, instance, primary), a.providerTitle(settings, primary.Provider))
	}
	fmt.Fprintf(&out, "- **Messages** %s\n", strs.Number(float64(len(messages))))
	out.WriteString(a.usageLines(r, session))
	if a.contexts != nil {
		out.WriteString(a.contextLines(r))
	}
	settings := a.settings(r)
	fmt.Fprintf(&out, "- **Approvals** %s\n", approvals.ModeShown(settings))
	switch own := a.approvals.Own(settings, id); {
	case a.approvals.Skipping(settings, id):
		fmt.Fprintf(&out, "- **%s** On\n", approvalsconfig.SkipTitle)
	case own != "":
		fmt.Fprintf(&out, "- **Approvals in this session** %s\n", approvals.ModeTitle(settings, own))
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
	} else if waiting > 0 {
		fmt.Fprintf(&out, "- **Queued** %s\n", strs.Count(waiting, "message"))
	}
	if why := a.paused(r); why != "" {
		fmt.Fprintf(&out, "- **Emergency stop** %s\n", why)
	}
	// When the session started and was last active, where a chat session lives, and the chat apps linked now (statuslines.go).
	out.WriteString(a.statusTail(r, session))
	return out.String(), nil
}

// Approvals handles /approvals: shows current approval status with no argument, sets or toggles this session's override with
// --session, updates/resets the profile mode otherwise, and hands the allowlist, suggestion and check words to the approvals service.
// Relaxing approvals requires an unguarded sender (heldBack) and holds a ticketed connection to the grant ApprovalsService.Mode holds.
// Whether a mode relaxes them depends on the session's mode now, so this check stays here and is no rule of the command.
func (a *Agent) Approvals(ctx context.Context, id, argument string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	id = r.sessionID()
	// The allowlist, suggestion and check words are the approvals service's (approvals.Words), which hold a loosening word back
	// themselves.
	if words := a.approvals.Words(); words != nil && words.Answers(argument) {
		return words.Run(ctx, a.config.In(r.profileName()), id, argument)
	}
	ask, ok := readApprovals(argument)
	if !ok {
		return "", errors.New("Usage: /approvals " + approvalsUsage)
	}
	settings := a.settings(r)
	profile := a.config.In(r.profileName())
	if a.asksLess(a.ownSettings(r), profile, id, ask) {
		if err := heldBack(ctx); err != nil {
			return "", err
		}
		if err := server.Demand(ctx, server.CanLower, "/approvals "+strings.TrimSpace(argument)); err != nil {
			return "", err
		}
	}
	switch {
	case ask.session && ask.named():
		return a.approvals.SetSessionMode(settings, id, ask.mode)
	case ask.session:
		return a.approvals.Skip(settings, id, !a.approvals.Skipping(settings, id))
	case !ask.named():
		return a.approvals.Standing(settings, id), nil
	}
	note := ""
	if ask.reset {
		note, err = a.approvals.ResetMode(profile)
	} else {
		note, err = a.approvals.SetMode(profile, ask.mode)
	}
	if err != nil {
		return "", err
	}
	// Session-specific approval modes override the profile setting as well as managed or environment overrides, unless the
	// entire process launched with approvals disabled.
	switch own := a.approvals.Own(settings, id); {
	case a.approvals.Launching(settings):
	case own != "" && own != approvals.Mode(profile):
		note += " This session has its own mode, " + approvals.ModeTitle(settings, own) + ", which takes precedence. /approvals default --session " +
			"makes it follow the profile."
	case own == "" && approvals.Mode(settings) != approvals.Mode(profile):
		note += " This session started with Mode set to " + approvals.ModeShown(settings) + ", which takes precedence."
	}
	return note, nil
}

// Profile shows or switches the session's profile, clearing per-profile provider, model, effort, and account overrides.
// Switching profiles changes all session protections at once (approvals, execution environment, and tools), so guarded senders
// are rejected (heldBack).
func (a *Agent) Profile(ctx context.Context, id, name string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	current, busy := r.profile, r.busy
	r.mu.Unlock()
	if name = strings.ToLower(strings.TrimSpace(name)); name == "" {
		dir := a.config.ProfileDir(current)
		return fmt.Sprintf("This session uses profile %s (stored in %s). Run /profile <name> to switch.",
			profile.Label(current, profile.ReadMeta(dir).DisplayName), fsx.Tilde(dir)), nil
	}
	switch {
	case name == current:
		return "This session already uses profile " + name + ".", nil
	case !a.config.Exists(name):
		return "", a.noProfile(id, name, current)
	case busy:
		return "", errors.New("Wait for the reply to finish, or stop it, before switching profiles.")
	}
	if err := heldBack(ctx); err != nil {
		return "", err
	}
	store, err := a.store()
	if err != nil {
		return "", err
	}
	if err := store.Move(a.ctx, r.sessionID(), name); err != nil {
		return "", err
	}
	r.mu.Lock()
	r.profile, r.provider, r.model, r.effort = name, "", "", ""
	r.failover, r.once = nil, nil
	if r.known != nil {
		cloned := proto.CloneOf(r.known)
		cloned.Profile = name
		r.known = cloned
	}
	r.mu.Unlock()
	a.moveWaits(r.sessionID(), current, name)
	// Clear profile-specific provider, model, effort, and account overrides.
	dropped := map[string]any{agentconfig.Provider: nil, agentconfig.Model: nil, agentconfig.Fallbacks: nil,
		agentconfig.ReasoningEffort: nil}
	for key := range r.own() {
		if strings.HasPrefix(key, providerconfig.Key+".") {
			dropped[key] = nil
		}
	}
	if err := a.keepOwn(a.ctx, r, dropped); err != nil {
		return "", err
	}
	a.changed(r)
	a.stir()
	return "Switched this session to profile " + name + ".", nil
}

// noProfile returns an error listing available profiles or suggesting /profiles if none exist.
func (a *Agent) noProfile(id, name, current string) error {
	names, err := profile.Names(a.config)
	if err != nil {
		return err
	}
	others := slices.DeleteFunc(names, func(other string) bool { return other == current })
	if len(others) > 0 {
		return fmt.Errorf("No profile named %s. Available profiles: %s.", name, strs.Or(others))
	}
	refusal := fmt.Sprintf("No profile named %s (%s is the only profile).", name, current)
	if store, err := a.store(); err == nil {
		if session, err := store.Get(a.ctx, id); err == nil && !surface.IsInteractive(platformOf(session)) {
			refusal += " Create a profile in /profiles."
		}
	}
	return errors.New(refusal)
}

// runCommand handles AgentService.Command, supporting sessionless commands, read-only lookup with post-rewrite
// write-gate re-verification, caller-scoped UI actions, and optional session notices. The service runs it once per request ID.
func (a *Agent) runCommand(ctx context.Context, request *agentv1.CommandRequest) (*agentv1.CommandResponse, error) {
	// A typed command carries text into a turn (/btw, /bg, /queue, /steer), so terminal paste debris is stripped as in Send.
	line := strings.TrimSpace(pasted.Sanitize(request.GetLine()))
	if line == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "The command is empty. Send a command such as /status.")
	}
	if !strings.HasPrefix(line, "/") {
		line = "/" + line
	}
	settings, err := server.Profile(ctx, a.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if sessionID := strings.TrimSpace(request.GetSessionId()); sessionID != "" {
		return a.runSessionCommand(ctx, sessionID, line, request)
	}
	return a.runSessionlessCommand(ctx, settings, line, request)
}

// runSessionlessCommand runs a slash command without a session when the resolved command declares Sessionless.
func (a *Agent) runSessionlessCommand(ctx context.Context, settings *config.Config, line string, request *agentv1.CommandRequest) (*agentv1.CommandResponse, error) {
	if _, ok := lang.Spoken(ctx); !ok && a.speak != nil {
		ctx = lang.With(ctx, a.speak(settings))
	}
	first, _, _ := strings.Cut(line, "\n")
	word, _, _ := slash.Split(first)
	folder := strings.TrimSpace(request.GetFolder())
	platform := surface.Normalize(request.GetSurface())
	command, argument, ok := a.slash.Command(settings, line)
	if !ok {
		if !named().MatchString(word) {
			return nil, connect.NewError(connect.CodeInvalidArgument, "That is not a slash command. Send text for the model as a message instead.")
		}
		return &agentv1.CommandResponse{
			Outcome: commandUnknown,
			Output:  a.unknownCommand(settings, folder, word, request.GetKnown()),
		}, nil
	}
	if a.hooks != nil && a.hooks.Has(settings, hooks.PreCommand) {
		verdict := a.hooks.PreCommand(ctx, settings, hooks.Command{
			Surface:  hooks.SurfaceClient,
			Name:     command.Name,
			Alias:    strings.ToLower(strings.TrimPrefix(word, "/")),
			Args:     argument,
			Platform: &platform,
		})
		switch verdict.Action {
		case hooks.Block, hooks.Handled:
			return &agentv1.CommandResponse{
				Outcome:  commandBlocked,
				Command:  command.Name,
				Argument: argument,
				Output:   verdict.Said(command.Name),
			}, nil
		case hooks.Rewrite:
			if command, argument, ok = a.slash.Command(settings, strings.TrimSpace("/"+verdict.Command+" "+verdict.Args)); !ok {
				return &agentv1.CommandResponse{
					Outcome: commandUnknown,
					Output:  a.unknownCommand(settings, folder, "/"+verdict.Command, request.GetKnown()),
				}, nil
			}
		}
	}
	if !command.Sessionless {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Sprintf("/%s requires a session. Open or select a session first.", command.Name))
	}
	ctx = tools.WithAuthor(ctx, tools.AuthorOf(ctx))
	ctx = tools.WithGuard(ctx, server.Held(ctx))
	call := &slash.Call{
		SessionID: "",
		Argument:  argument,
		Cwd:       folder,
		Platform:  platform,
		Client:    a.caller(ctx, platform),
		Config:    settings,
	}
	var note string
	err := commandRestriction(settings, command, call.From(ctx), folder, argument)
	if err == nil {
		note, err = command.Run(ctx, call)
	}
	var uiAction *slashv1.UiAction
	if err == nil && call.UiAction != nil {
		uiAction = call.UiAction.Proto()
	}
	if err != nil {
		note = refused(ctx, err)
	}
	outcome := &commandOutcome{}
	outcome.ran(command.Name, argument, note, err != nil)
	return &agentv1.CommandResponse{
		Outcome:  outcome.outcome,
		Command:  outcome.command,
		Argument: outcome.argument,
		Output:   outcome.output,
		UiAction: uiAction,
	}, nil
}

// runSessionCommand runs a slash command bound to sessionID, deferring exclusive write ownership for read-only commands
// unless a pre_command hook rewrites the command into a mutating one. A command whose output the caller asks to post to the session
// as a notice writes to the session, so it is gated like any write even when the command itself is read-only.
func (a *Agent) runSessionCommand(ctx context.Context, sessionID, line string, request *agentv1.CommandRequest) (*agentv1.CommandResponse, error) {
	r, err := a.look(ctx, request.GetProfile(), sessionID)
	if err != nil {
		return nil, err
	}
	// The queue position the command is measured from, read from the run the command writes through: the run gated below, or the one
	// verifyWrite gates when a hook turns a read-only command into a mutating one.
	before := 0
	var verifyWrite func(context.Context) (*run, error)
	if cmd, _, ok := a.slash.Command(a.ownSettings(r), line); ok && cmd.ReadOnly && !request.GetNotify() {
		verifyWrite = func(ctx context.Context) (*run, error) {
			gated, err := a.gate(ctx, request.GetProfile(), sessionID)
			if err != nil {
				return nil, err
			}
			gated.mu.Lock()
			before = gated.seq
			gated.mu.Unlock()
			return gated, nil
		}
	} else {
		r, err = a.gate(ctx, request.GetProfile(), sessionID)
		if err != nil {
			return nil, err
		}
	}
	if !a.commandLine(r, line) {
		return nil, connect.NewError(connect.CodeInvalidArgument, "That is not a slash command. Send text for the model as a message instead.")
	}
	r.mu.Lock()
	before = r.seq
	r.mu.Unlock()
	outcome := &commandOutcome{}
	var uiAction *slashv1.UiAction
	r, err = a.wroteRun(ctx, r, writing{
		text:        line,
		known:       request.GetKnown(),
		surface:     request.GetSurface(),
		folder:      strings.TrimSpace(request.GetFolder()),
		notify:      request.GetNotify(),
		outcome:     outcome,
		uiAction:    &uiAction,
		verifyWrite: verifyWrite,
		byline:      byline{author: tools.AuthorOf(ctx)},
	})
	if err != nil {
		return nil, err
	}
	var queued, released bool
	var renewed string
	if !r.reading {
		r.mu.Lock()
		queued = r.seq != before
		r.mu.Unlock()
		released = a.here(r.sessionID()) != r
		renewed = r.renewedTo()
		a.touch(server.WindowID(ctx), r.sessionID())
	}
	return &agentv1.CommandResponse{
		Outcome:  outcome.outcome,
		Command:  outcome.command,
		Argument: outcome.argument,
		Output:   outcome.output,
		Queued:   queued,
		Released: released,
		Renewed:  renewed,
		UiAction: uiAction,
	}, nil
}
