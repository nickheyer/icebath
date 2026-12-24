package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Bot delivery statuses a BotChats registrant reports. Queued and running deliveries are still open, and every other status is final.
const (
	BotQueued    = "queued"
	BotRunning   = "running"
	BotSettled   = "settled"
	BotCancelled = "cancelled"
)

// botWait is how long a session chat request waits for the Bot Session to answer before it reports the delivery as still queued.
const botWait = 5 * time.Minute

// BotReceipt is the outcome of a message the profile's Bot Session took as a bot delivery.
type BotReceipt struct {
	// Delivery is the bot delivery ID, and Session is the Bot Session the message landed in.
	Delivery, Session string
	// Status is one of queued, running, settled, failed, cancelled, refused or ambiguous.
	Status string
	// Reason is the failure or refusal code, and Error is the message that explains it.
	Reason, Error string
	// Reply is the Bot Session's answer, and Silent reports that it chose not to answer.
	Reply  string
	Silent bool
}

// open reports whether the delivery is still queued or running.
func (b BotReceipt) open() bool {
	return b.Status == BotQueued || b.Status == BotRunning
}

// failed returns the 502 failure for a delivery that ended without an answer.
func (b BotReceipt) failed() *failure {
	return &failure{Status: http.StatusBadGateway, Kind: serverError, Code: strs.Filled(b.Reason, b.Status),
		Message: strs.Filled(b.Error, "The Bot Session delivery ended as "+b.Status+" without an answer. Send the message again.")}
}

// BotChats is an optional Registrant ability that owns each profile's Bot Session. Messages sent to that session through the generic
// session and run routes enter it as bot deliveries, so they get the delivery record, the queue, the loop guard and the answer routing.
type BotChats interface {
	// BotChat answers a session create titled sessions.BotChat with the profile's Bot Session, creating it the way a delivery does, or
	// returns the create fields it refuses (sorted) because the Bot Session runs on the profile's own model and prompt.
	BotChat(ctx context.Context, cfg *config.Config, fields []string) (*sessionsv1.Session, []string, error)
	// BotTurn admits text as a bot delivery when session is the profile's Bot Session or one of its continuations, and waits up to
	// wait for it to end. It reports false when session is not the Bot Session. A refused delivery is a receipt with status refused.
	// The error is only for a failure to read or write the delivery store.
	BotTurn(ctx context.Context, cfg *config.Config, session, text string, author tools.Author, wait time.Duration) (BotReceipt, bool, error)
	// BotWait waits up to wait for the delivery to end and returns its receipt.
	BotWait(ctx context.Context, cfg *config.Config, delivery string, wait time.Duration) (BotReceipt, error)
	// BotStop cancels a queued or running delivery and returns its receipt.
	BotStop(ctx context.Context, cfg *config.Config, delivery, why string) (BotReceipt, error)
}

// botChats returns the registrant that owns Bot Sessions, if one is registered.
func (a *API) botChats() (BotChats, bool) {
	return capability[BotChats](&a.Registry)
}

// botCreate answers a session create titled as the Bot Session through the bots plugin, reporting false when the ordinary create runs.
func (a *API) botCreate(w http.ResponseWriter, r *http.Request, cfg *config.Config, title string, fields []string) (bool, error) {
	chats, ok := a.botChats()
	if !ok || title != sessions.BotChat {
		return false, nil
	}
	chat, refused, err := chats.BotChat(r.Context(), cfg, fields)
	if err != nil {
		return true, err
	}
	if len(refused) > 0 {
		return true, botFieldsRefused(refused)
	}
	a.sessionAnswer(w, http.StatusCreated, chat)
	return true, nil
}

// botFieldsRefused refuses a request that makes the Bot Session with fields the bots plugin refused to set.
func botFieldsRefused(refused []string) *failure {
	return &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "bot_chat_parameters_unsupported",
		Message: "Bot Session creation refused: " + strings.Join(refused, ", ") + " cannot be set, because the Bot Session runs on " +
			"the profile's own model and prompt."}
}

// isBotSession reports whether session is cfg's profile's Bot Session or one of its continuations.
func (a *API) isBotSession(ctx context.Context, cfg *config.Config, session string) (bool, error) {
	if session == "" {
		return false, nil
	}
	store, err := a.runner.Store(cfg)
	if err != nil {
		return false, err
	}
	chat, err := store.Titled(ctx, cfg.Profile(), sessions.BotChat)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	case chat == nil || chat.GetProfile() != cfg.Profile() || chat.GetTitle() != sessions.BotChat:
		return false, nil
	case session == chat.GetId():
		return true, nil
	}
	lineage, err := store.Lineage(ctx, chat.GetId())
	if err != nil {
		return false, err
	}
	return slices.Contains(lineage, session), nil
}

// botAdmit hands a text-only message aimed at the profile's Bot Session to the bots plugin and waits up to wait for its outcome. It
// reports false when no bots plugin is registered or the session is not the Bot Session. It refuses attachments aimed at the Bot Session
// so they never bypass the bot queue, model lock, or loop guard, and anything else the message sets that the Bot Session cannot take
// (asking.botless), so nothing a caller asked for is dropped. New requests are refused while the server shuts down, Emergency Stop is
// active, or the profile is at its concurrency limit.
func (a *API) botAdmit(ctx context.Context, cfg *config.Config, session string, ask asking, wait time.Duration) (BotReceipt, BotChats, bool,
	error) {
	chats, ok := a.botChats()
	if !ok {
		return BotReceipt{}, nil, false, nil
	}
	if len(ask.media) > 0 || len(ask.botless) > 0 {
		ours, err := a.isBotSession(ctx, cfg, session)
		if err != nil || !ours {
			return BotReceipt{}, nil, false, err
		}
		if len(ask.media) > 0 {
			return BotReceipt{}, nil, false, &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "bot_chat_media_unsupported",
				Message: "Bot Session messages cannot include media attachments. Send plain text instead."}
		}
		return BotReceipt{}, nil, false, &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "bot_chat_parameters_unsupported",
			Message: "A message to the Bot Session cannot set " + strs.And(ask.botless) + ", because the Bot Session runs on the profile's " +
				"own model, instructions, approvals and settings. Send the message without them."}
	}
	if err := a.refusing(cfg); err != nil {
		return BotReceipt{}, nil, false, err
	}
	defer a.attend()()
	receipt, ours, err := chats.BotTurn(ctx, cfg, session, ask.text, ask.author, wait)
	if err != nil || !ours {
		return BotReceipt{}, nil, false, err
	}
	receipt.Session = strs.Filled(receipt.Session, session)
	return receipt, chats, true, nil
}

// botFields lists, in order, what a message sets beyond its text that the Bot Session cannot take: instructions, a model route, session
// overrides, a reasoning effort, a service tier and yolo. The Bot Session runs on the profile's own model, instructions, approvals and
// settings.
func botFields(route modelRoute, system string, asked tuning, overrides, yolo bool) []string {
	var out []string
	for _, field := range []struct {
		name string
		set  bool
	}{{"instructions", strings.TrimSpace(system) != ""}, {"model", route != (modelRoute{})}, {"overrides", overrides},
		{"reasoning_effort", asked.effort != ""}, {"service_tier", asked.speed != ""}, {"yolo", yolo}} {
		if field.set {
			out = append(out, field.name)
		}
	}
	return out
}

// launched reports whether a run's session overrides set anything.
func launched(launch runner.Launch) bool {
	return len(launch.Skills) > 0 || launch.MaxTurns != nil || launch.RunBudget != nil || launch.PassSessionID != nil ||
		launch.IgnoreRules != nil || launch.IgnoreUserConfig != nil || launch.SafeMode != nil || launch.Checkpoints != nil
}

// botChatCompletion answers a non-streaming /v1/chat/completions request through the Bot Session when session is the Bot Session,
// reporting false when ordinary chat completion handling applies.
func (a *API) botChatCompletion(ctx context.Context, cfg *config.Config, session, given string, ask asking, id, model string,
	created int64, headers map[string]string) (int, any, bool, error) {
	receipt, _, ours, err := a.botAdmit(ctx, cfg, session, ask, botWait)
	if err != nil || !ours {
		return 0, nil, false, err
	}
	if given == "" {
		headers[sessionHeader] = strs.Filled(receipt.Session, session)
	}
	switch {
	case receipt.Status == BotSettled:
		text := ""
		if !receipt.Silent {
			text = a.inlined(cfg, receipt.Reply)
		}
		return http.StatusOK, map[string]any{"id": id, "object": "chat.completion", "created": created, "model": model,
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}},
			"usage":   chatUsage(usage{}), "delivery_id": receipt.Delivery}, true, nil
	case receipt.open():
		msg := "The Bot Session has not answered yet. The delivery is still " + receipt.Status + ". Read the session later for its reply."
		headers["X-Icebath-Completed"], headers["X-Icebath-Partial"] = "false", "false"
		headers["X-Icebath-Error"] = strs.Clip(strs.Line(msg), 200)
		return http.StatusGatewayTimeout, map[string]any{"error": map[string]any{"message": msg, "type": serverError, "param": nil,
			"code": "bot_chat_queued", "delivery_id": receipt.Delivery}}, true, nil
	default:
		told := receipt.failed()
		msg := scrubbed(cfg.Profile(), told.Message)
		reason := "error"
		reply := runner.Reply{Session: receipt.Session, Failure: msg, Reason: receipt.Reason}
		if receipt.Status == BotCancelled {
			reason, reply.Stopped = "cancelled", true
		}
		headers["X-Icebath-Completed"], headers["X-Icebath-Partial"] = "false", "false"
		headers["X-Icebath-Error"] = strs.Clip(strs.Line(msg), 200)
		return told.Status, map[string]any{"error": map[string]any{"message": msg, "type": told.Kind, "param": nil, "code": told.Code,
			"delivery_id": receipt.Delivery, "icebath": extras(reply, reason, false)}}, true, nil
	}
}

// botChatStream answers a streaming /v1/chat/completions request through the Bot Session when session is the Bot Session,
// reporting false when ordinary streaming chat completion handling applies.
func (a *API) botChatStream(w http.ResponseWriter, r *http.Request, cfg *config.Config, session, given string, ask asking, id,
	model string, created int64, headers map[string]string) (bool, error) {
	ctx := r.Context()
	receipt, chats, ours, err := a.botAdmit(ctx, cfg, session, ask, 0)
	if err != nil || !ours {
		return false, err
	}
	defer a.attend()()
	if given == "" {
		headers[sessionHeader] = strs.Filled(receipt.Session, session)
	}
	out := events(w, headers)
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	}
	out.send("", chunk(map[string]any{"role": "assistant"}, nil))
	deadline := time.Now().Add(botWait)
	for receipt.open() {
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		next, err := chats.BotWait(ctx, cfg, receipt.Delivery, min(left, keepalive))
		if ctx.Err() != nil {
			return true, nil
		}
		if err != nil {
			msg := scrubbed(cfg.Profile(), plain(err))
			last := chunk(map[string]any{}, "error")
			last["usage"] = chatUsage(usage{})
			last["error"] = map[string]any{"message": msg, "type": "agent_error"}
			last["icebath"] = extras(runner.Reply{Session: receipt.Session, Failure: msg}, "error", false)
			out.send("", last)
			out.send("", "[DONE]")
			return true, nil
		}
		next.Session = strs.Filled(next.Session, receipt.Session)
		receipt = next
		if receipt.open() && !out.beat() {
			return true, nil
		}
	}
	switch {
	case receipt.Status == BotSettled:
		if !receipt.Silent {
			if text := a.inlined(cfg, receipt.Reply); strings.TrimSpace(text) != "" {
				out.send("", chunk(map[string]any{"content": text}, nil))
			}
		}
		last := chunk(map[string]any{}, "stop")
		last["usage"] = chatUsage(usage{})
		out.send("", last)
	case receipt.open():
		msg := "The Bot Session has not answered yet. The delivery is still " + receipt.Status + ". Read the session later for its reply."
		last := chunk(map[string]any{}, "error")
		last["usage"] = chatUsage(usage{})
		last["error"] = map[string]any{"message": msg, "type": "agent_error"}
		last["icebath"] = extras(runner.Reply{Session: receipt.Session, Failure: msg}, "error", false)
		out.send("", last)
	default:
		msg := scrubbed(cfg.Profile(), receipt.failed().Message)
		reason := "error"
		reply := runner.Reply{Session: receipt.Session, Failure: msg, Reason: receipt.Reason}
		if receipt.Status == BotCancelled {
			reason, reply.Stopped = "cancelled", true
		}
		last := chunk(map[string]any{}, reason)
		last["usage"] = chatUsage(usage{})
		last["error"] = map[string]any{"message": msg, "type": "agent_error"}
		last["icebath"] = extras(reply, reason, false)
		out.send("", last)
	}
	out.send("", "[DONE]")
	return true, nil
}

// botAnswer runs a session chat message through the Bot Session and writes the synchronous envelope, reporting false when the message
// is not for the Bot Session.
func (a *API) botAnswer(w http.ResponseWriter, r *http.Request, cfg *config.Config, session *sessionsv1.Session, ask asking) (bool, error) {
	receipt, _, ours, err := a.botAdmit(r.Context(), cfg, session.GetId(), ask, botWait)
	if err != nil || !ours {
		return false, err
	}
	w.Header().Set(sessionHeader, receipt.Session)
	switch {
	case receipt.Status == BotSettled:
		reply := receipt.Reply
		if receipt.Silent {
			reply = ""
		}
		Write(w, http.StatusOK, map[string]any{"object": "icebath.session.chat.completion", "status": runCompleted,
			"session_id": receipt.Session, "message": map[string]any{"role": "assistant", "content": reply}, "usage": map[string]any{},
			"runtime": map[string]any{}, "delivery_id": receipt.Delivery})
	case receipt.open():
		Write(w, http.StatusAccepted, map[string]any{"object": "icebath.session.chat.queued", "session_id": receipt.Session,
			"status": receipt.Status, "delivery_id": receipt.Delivery,
			"message": "The Bot Session has not answered yet. Read the session later for its reply."})
	default:
		return true, receipt.failed()
	}
	return true, nil
}

// botStream runs a session chat message through the Bot Session and streams the outcome as session chat events with keepalives while
// the delivery is open, reporting false when the message is not for the Bot Session.
func (a *API) botStream(w http.ResponseWriter, r *http.Request, cfg *config.Config, session *sessionsv1.Session, ask asking,
	said string) (bool, error) {
	ctx := r.Context()
	receipt, chats, ours, err := a.botAdmit(ctx, cfg, session.GetId(), ask, 0)
	if err != nil || !ours {
		return false, err
	}
	defer a.attend()()
	out := events(w, map[string]string{sessionHeader: receipt.Session})
	run := "run_" + strs.Random(12)
	out.send("run.started", map[string]any{"run_id": run, "session_id": receipt.Session, "delivery_id": receipt.Delivery,
		"user_message": map[string]any{"role": "user", "content": said}, "runtime": map[string]any{}})
	deadline := time.Now().Add(botWait)
	for receipt.open() {
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		next, err := chats.BotWait(ctx, cfg, receipt.Delivery, min(left, keepalive))
		if ctx.Err() != nil {
			return true, nil
		}
		if err != nil {
			out.send("error", map[string]any{"message": scrubbed(cfg.Profile(), plain(err)), "code": "bot_chat_unavailable",
				"delivery_id": receipt.Delivery})
			out.send("done", map[string]any{})
			return true, nil
		}
		next.Session = strs.Filled(next.Session, receipt.Session)
		receipt = next
		if receipt.open() && !out.beat() {
			return true, nil
		}
	}
	switch {
	case receipt.Status == BotSettled:
		message, reply := "msg_"+strs.Random(12), receipt.Reply
		if receipt.Silent {
			reply = ""
		}
		out.send("message.started", map[string]any{"message": map[string]any{"id": message, "role": "assistant"}})
		out.send("assistant.completed", map[string]any{"message_id": message, "session_id": receipt.Session, "content": reply,
			"completed": true, "partial": false, "interrupted": false, "delivery_id": receipt.Delivery, "runtime": map[string]any{}})
		out.send("run.completed", map[string]any{"run_id": run, "session_id": receipt.Session, "message_id": message, "completed": true,
			"delivery_id": receipt.Delivery, "usage": map[string]any{}, "runtime": map[string]any{}})
	case receipt.open():
		out.send("run.queued", map[string]any{"run_id": run, "session_id": receipt.Session, "status": receipt.Status,
			"delivery_id": receipt.Delivery})
	default:
		told := receipt.failed()
		out.send("error", map[string]any{"message": scrubbed(cfg.Profile(), told.Message), "code": told.Code, "delivery_id": receipt.Delivery})
	}
	out.send("done", map[string]any{})
	return true, nil
}

// botRun starts a /v1/runs run whose message the Bot Session took as a bot delivery. The run's owner and delivery are recorded, so the
// run is followed again from the delivery after a restart.
func (a *API) botRun(cfg *config.Config, chats BotChats, receipt BotReceipt, model, owner string) *tracked {
	id := "run_" + strs.Random(16)
	a.own(cfg, id, owned{Scope: owner, Delivery: receipt.Delivery, Session: receipt.Session, Model: model})
	return a.botFollow(cfg, chats, id, receipt, model, owner, time.Now())
}

// botAgain follows a Bot Session run that an earlier process started, from its delivery's current receipt. The delivery outlives the
// process, so the run reports how the Bot Session answered it.
func (a *API) botAgain(ctx context.Context, cfg *config.Config, id string, found owned) (*tracked, error) {
	chats, ok := a.botChats()
	if !ok {
		return nil, &failure{Status: http.StatusServiceUnavailable, Kind: serverError, Code: "bot_chat_unavailable",
			Message: "Run " + id + " is a message the Bot Session took, and no bots plugin is loaded to report it. Enable the bots plugin and " +
				"read the run again."}
	}
	receipt, err := chats.BotWait(ctx, cfg, found.Delivery, 0)
	if err != nil {
		return nil, missing("run_not_found", "Run %s was a message to the Bot Session whose delivery can no longer be read. %s", id,
			strs.Full(plain(err)))
	}
	receipt.Session = strs.Filled(receipt.Session, found.Session)
	return a.botFollow(cfg, chats, id, receipt, found.Model, found.Scope, found.At), nil
}

// botFollow tracks run id, which a Bot Session delivery carries, and follows the delivery to its end: the receipt decides the run's
// status, and stopping the run cancels the delivery. It returns the run already tracked under id when there is one.
func (a *API) botFollow(cfg *config.Config, chats BotChats, id string, receipt BotReceipt, model, owner string, created time.Time) *tracked {
	run := &tracked{api: a, id: id, profile: cfg.Profile(), model: model, owner: owner, created: created, updated: time.Now(),
		session: receipt.Session, status: runQueued, waiting: map[chan struct{}]struct{}{}, delivery: receipt.Delivery, bots: chats}
	if !receipt.open() {
		a.botEnd(cfg, run, receipt)
		a.mu.Lock()
		if known := a.live[id]; known != nil {
			a.mu.Unlock()
			return known
		}
		a.live[id] = run
		a.mu.Unlock()
		a.prune()
		return run
	}
	ctx, cancel := context.WithCancel(a.runner.Context())
	run.cancel = cancel
	if receipt.Status == BotRunning {
		run.status = runRunning
		run.event("run.started", map[string]any{"delivery_id": receipt.Delivery, "session_id": receipt.Session})
	} else {
		run.event("run.queued", map[string]any{"delivery_id": receipt.Delivery, "session_id": receipt.Session})
	}
	a.mu.Lock()
	if known := a.live[id]; known != nil {
		a.mu.Unlock()
		cancel()
		return known
	}
	a.live[id] = run
	a.mu.Unlock()
	a.prune()
	release := a.attend()
	go func() {
		defer release()
		defer cancel()
		for receipt.open() {
			next, err := chats.BotWait(ctx, cfg, receipt.Delivery, botWait)
			if ctx.Err() != nil {
				run.mu.Lock()
				asked := run.status == runStopping
				run.mu.Unlock()
				if !asked {
					// The server is shutting down: the delivery carries on in the bot queue and the Bot Session keeps its answer.
					return
				}
				// A stop cancelled the wait, so the delivery is cancelled too and its final receipt ends the run.
				stopped, stopErr := chats.BotStop(context.WithoutCancel(ctx), cfg, receipt.Delivery, "The run was stopped.")
				if stopErr != nil || stopped.open() {
					stopped = BotReceipt{Delivery: receipt.Delivery, Session: receipt.Session, Status: BotCancelled}
				}
				next, err = stopped, nil
			}
			if err != nil {
				run.end(runner.Reply{Session: receipt.Session, Failure: "The Bot Session delivery could not be read. " + strs.Full(plain(err))}, "",
					nil)
				return
			}
			next.Session = strs.Filled(next.Session, receipt.Session)
			receipt = next
			run.botStatus(receipt)
		}
		a.botEnd(cfg, run, receipt)
	}()
	return run
}

// botEnd settles a tracked Bot Session run from its terminal delivery receipt.
func (a *API) botEnd(cfg *config.Config, run *tracked, receipt BotReceipt) {
	reply, output := runner.Reply{Session: receipt.Session, Reason: receipt.Reason}, ""
	switch receipt.Status {
	case BotSettled:
		if !receipt.Silent {
			output = receipt.Reply
		}
		reply.Text = output
	case BotCancelled:
		reply.Stopped = true
	default:
		reply.Failure = receipt.failed().Message
	}
	run.end(reply, a.inlined(cfg, output), nil)
}

// botStatus moves a Bot Session run from queued to running once its delivery is claimed.
func (t *tracked) botStatus(receipt BotReceipt) {
	t.mu.Lock()
	moved := t.status == runQueued && receipt.Status == BotRunning
	if moved {
		t.status = runRunning
	}
	t.mu.Unlock()
	if moved {
		t.event("run.started", map[string]any{"delivery_id": receipt.Delivery})
	}
}
