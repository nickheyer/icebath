package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	agentprompt "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/web"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// queued represents a pending user message, notice, or compaction job waiting for a turn.
type queued struct {
	// Text sent to the model.
	text string
	// User-typed text shown in transcripts and titles (defaults to text when empty).
	display string
	// Explicit compaction job running in place of a turn (nil on normal messages).
	compact *compactJob
	// Image attachments passed to the model (e.g. from subagent tasks).
	media []*sessionsv1.Media
	// Platform message ID from chat integrations used for reply/edit lookup (empty for app clients).
	platform string
	// True for system/background notices rather than user-authored messages.
	notice bool
	// True when spoken in voice mode so the turn uses the voice-mode model.
	voice bool
	// Store admission ID tracked until the turn settles (empty if unrecorded).
	admission string
	// Hidden from user-facing transcripts (e.g. standing-goal continuation prompts).
	hidden bool
	// Belongs to the active standing goal, so pausing/clearing/resetting the goal purges it.
	goal bool
	// Mixture-of-agents preset override for this message only (from /moa).
	mixture string
	// Optional context wrapper for the turn (e.g. /review memory scope).
	scope func(context.Context) context.Context
	// Monotonic sequence ID assigned when queued.
	seq int
	// True when enqueued programmatically (e.g. loops/webhooks), using ticket to notify completion waiters.
	auto   bool
	ticket *ticket
	// Per-turn configuration overrides for requests in an existing session.
	wants *wants
	// User-typed message with long pastes folded into chips for display (defaults to text when empty).
	chipped string
	// Admission record was settled when leaving an evicted run and must be re-recorded on this run.
	carried bool
	// Left an evicted idle run and waits for normal turn ordering in the next run without holding a client waiter.
	idle bool
	// Background delegation ID for this delivered result (reclaimed if the session is evicted before read).
	owed string
	// Further background delegation IDs whose results ride in this item's text, and every result the item carries, oldest first,
	// once results that arrived together were joined into one turn (delegation.go).
	siblings, blocks []string
	// Display title shown in the queue for late background results.
	title string
	// Deferred background results wait for the next user message or manual queue release instead of starting a turn immediately.
	late bool
	// Caller identity, request ID, and room membership guard carried through admission.
	principal authority.Principal
	request   string
	hosted    authority.MemberGuard
	// Origin marker (approvals.Started*) when initiated by icebath rather than a user.
	started string
	// Chat user who initiated the turn, if any.
	asker approvals.Asker
	// True when submitted while an attached interactive viewer can answer prompts.
	viewer bool
	// Author metadata supplied by the ingress transport.
	byline
	// Flags classifying internal diagnostics, subagent auto-resumes, and parent wakeups.
	diagnostic, resumes, wakes bool
	// Notice category and deduplication key.
	kind, key string
	// Background process heartbeat payload, if this is a heartbeat notice.
	beat *tools.Beat
	// Data usage restrictions inherited from delegated subagent work.
	dataUse []string
	// True for a proactive wakeup, such as a heartbeat, whose linked chats show only its final reply.
	quiet bool
	// True for a message an integration sent rather than a person, whose turn lets the session's running background work finish
	// before it supersedes it (forks.go awaitForks).
	waiting bool
	// Chat message a turn resumed after a restart answers. Its row was written before the restart, so it is not the row's platform
	// ID a second time.
	answers string
}

// admitted returns a copy of q tagged with its store admission ID.
func (q queued) admitted(admission string) queued {
	q.admission = admission
	return q
}

// Notices appended once to the last tool result before the next model request.
const (
	budgetWarning = "[SYSTEM NOTICE: iteration budget checkpoint] You have used %d of %d iterations. Checkpoint durable progress now, then " +
		"continue the task. Do not stop solely because of this warning."
	runBudgetWrapup = "[SYSTEM NOTICE: run time budget nearly exhausted] Run time budget nearly exhausted. Stop new discovery/verification work " +
		"now. Produce the required final deliverable (answer/JSON/summary) from the state you already have, completing only mandatory writes."
	// Appended when max tool iterations are reached to request a final summary.
	summaryRequest = "You've reached the maximum number of tool-calling iterations allowed. Please provide a final response summarizing what " +
		"you've found and accomplished so far, without calling any more tools."
	// Prompt nudge sent when a model reply contains neither visible text nor tool calls.
	unfinishedNudge = "[System: Your previous response never gave a visible answer or a tool call. Do not keep thinking. Give your final " +
		"answer as plain text now, or make the tool call you were planning.]"
	unfinishedRetries = 3
	// Prompt nudge injected when LSP diagnostics arrive for edited files after tool results returned.
	lateVerdicts = "[System note: the language server reported problems in files you edited this turn, after those tool results had returned. " +
		"Fix them if they are real, then give your final answer.]"
)

const (
	// Maximum late LSP follow-up rounds and wait timeout before finalizing.
	lateVerdictRounds = 3
	lateVerdictWait   = 5 * time.Second
	// Interim finish reasons while the stop gate keeps the turn active for verification/completion hooks.
	verificationRequired = "verification_required"
	heldOpen             = "terminal_required"
	verifyHookContinue   = "verify_hook_continue"
)

// bareMarker matches standalone bracketed scaffolding tokens emitted alongside tool calls.
var bareMarker = lazyRegexp(`^\[[A-Za-z_][A-Za-z0-9_.-]*\]$`)

// turn executes one complete conversation turn: persisting the user message, pinning tool definitions,
// and running the model/tool loop until completion, iteration cap, guardrail halt, or cancellation.
func (a *Agent) turn(ctx context.Context, r *run, q queued) (err error) {
	// Ensure prompt cache turn bookkeeping closes exactly once after start.
	cacheTurn := false
	defer func() {
		if cacheTurn {
			a.cacheTurnEnd(r)
		}
	}()
	// A person's turn ends the background forks of earlier turns at once. A message an integration sent lets them finish first, so it
	// never cancels the work it may report on, and its hooks wait for other background work of the session by the same rule (forks.go).
	if q.waiting && r.subagent() == nil {
		var unwait func()
		ctx, unwait = a.awaitForks(ctx, r)
		defer unwait()
	}
	// Fence background extension forks from prior turns before writing anything (forks.go).
	a.fenceForks(r)
	// Return unpersisted background delegation results to the queue on failure.
	landed := false
	if q.owed != "" {
		defer func() {
			if !landed {
				a.holdBack(r, q)
			}
		}()
	}
	// landing marks the background delegation result as persisted so it is not re-queued.
	landing := func() {
		if q.owed != "" && !landed {
			landed = true
			for _, id := range q.delegations() {
				a.async.told(id)
			}
		}
	}
	store, err := a.store()
	if err != nil {
		return err
	}
	// boundary is the starting row ID for removing content-filter/oversized turns from model history after turn hooks run.
	boundary := int64(0)
	// anchor and own identify the canonicalization split boundary (this turn's message if stored, otherwise the prior tail row).
	anchor, own := "", false
	defer func() {
		safety := safetyRefusal(err)
		oversized := !safety && a.oversized(r, err)
		// A reply that failed because the session outgrew the model leaves the message it started from out of the session, so the
		// next attempt is not larger still (overflow.go). Only a stored user turn of the session itself is taken out.
		outgrown := !safety && !oversized && boundary > 0 && r.subagent() == nil && outgrewWindow(err)
		if !safety && !oversized && !outgrown {
			return
		}
		// Release the turn lease first so RetainRefused can rewind the active turn's rows cleanly.
		r.mu.Lock()
		lease := r.lease
		r.mu.Unlock()
		lease.release()
		switch {
		case safety:
			err = a.retainRefused(ctx, store, r, boundary, err, lang.Of(a.speaking(ctx, r)).Copy(refusedNoticeName, refusedNotice),
				"That message was taken out of the conversation, so the session is not stuck: ask something else to continue. If a later "+
					"message is refused too, start a new session with /new.")
		case oversized:
			err = a.retainRefused(ctx, store, r, boundary, err, oversizedNotice,
				"That message was left out of the conversation, so the session does not grow past what the model takes. Run /compress or "+
					"start a new session with /new.")
		default:
			err = a.retainRefused(ctx, store, r, boundary, err, oversizedNotice, outgrownTold)
		}
	}()
	session, err := store.Get(ctx, r.sessionID())
	if err != nil {
		return err
	}
	r.reread(session)
	a.restore(ctx, r)
	// Resolve deferred auto-fixable provider selection if none was resolved at session start.
	a.fixLate(ctx, r)
	// Apply one-turn /once model override for direct user turns and restore afterward.
	if a.takeOnce(ctx, r, r.subagent() == nil && !q.notice && !q.auto && !q.hidden) {
		defer a.endOnce(ctx, r)
	}
	settings := a.settings(r)
	// A session whose profile moved its commands to another backend leaves the old environment, its jobs and its folder behind
	// before the turn runs a command (policyrefresh.go).
	if a.terminal != nil && r.subagent() == nil {
		a.terminal.Switched(ctx, settings, r.sessionID())
	}
	// Disclose any fallback switch deferred from a non-user turn (fallback.go).
	a.discloseFallback(ctx, r, settings, q)
	// Bracket the turn for prompt cache TTL and inactivity tracking.
	a.cacheTurnStart(r)
	cacheTurn = true
	surface := platformOf(session)
	// Model requests name the surface the reply serves. A /bg task serves the session that started it (background.go).
	requested := a.requestSource(ctx, store, session)
	// Emit turn start/end lifecycle hooks for this turn.
	ctx, th := a.beginTurn(ctx, r, settings, session, surface, cmp.Or(q.display, q.text))
	defer func() { a.endTurn(ctx, r, settings, th, err) }()
	th.author, th.notice = q.author, q.notice
	th.source = surfaceOf(session)
	muted := q.diagnostic && a.quiet(settings, session)
	r.mu.Lock()
	r.turnID, r.turnRow = th.ID, 0
	// A message an integration sent is nobody's chat message either: its turn takes no person's waiting message for its own, so it
	// neither moves the chat's activity clock nor answers to whoever wrote last.
	r.turnAnswers, r.turnUnasked = cmp.Or(q.platform, q.answers), q.started != "" || q.notice || q.goal || q.quiet || q.waiting
	// Mute diagnostic turns on quiet interfaces until background verification completes (muted.go).
	r.muted = muted
	// Watchers learn the turn's ID, which a Stop may name, whether it is a quiet wakeup, and what it answers: the chat message it
	// was sent as, or nobody's message when icebath began it by itself, so a linked chat holds each reply to its own message
	// (chats.go).
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_TurnStarted{TurnStarted: &agentv1.TurnStart{TurnId: th.ID, Quiet: r.quiet,
		Answers: r.turnAnswers, Unasked: r.turnUnasked}}})
	r.mu.Unlock()
	env := &tools.Env{Cwd: session.GetDirectory(), Config: settings, OneShot: r.oneshot, Client: r.shell(), Platform: surface,
		Peer: session.GetPeer()}
	// A session its chat moved past binds this computer's view, so what the turn schedules or sends for "here" never reaches the chat
	// (detached.go).
	if a.movedPast(ctx, store, session) {
		env.Platform, env.Peer = detachedSurface, nil
	}
	// Pass author, notice flag, and git worktree tracking into tool environments (worktrees.go).
	env.Author = th.author
	env.Notice = th.notice
	env.Worked = a.worked(r, env.Cwd)
	if a.terminal != nil {
		env.Visible = func(host string) string { return a.terminal.Visible(settings, host) }
		// Large results spill where the session's commands can read them when that environment does not share this machine's files.
		env.Sandbox = a.terminal.Sandbox(settings, r.sessionID(), env.Cwd)
	}
	finite := r.finite.Load()
	r.mu.Lock()
	turnStarted, turnAsker, turnViewer := r.started, r.asker, r.viewer
	r.mu.Unlock()
	asking := approvals.Context{Session: r.sessionID(), Config: r.unattending(settings), Source: surfaceOf(session), Finite: finite, Launched: r.launched.Load(),
		Started: turnStarted, Asker: turnAsker, Viewer: turnViewer, Viewing: func() bool { return a.viewed(r) }, Fork: forkContext(ctx), Activity: func(text string) {
			// Persist session activity status through the receipt stream when active.
			var err error
			stream := r.writesThrough()
			unknown := sessions.ProvenanceUnknown
			switch {
			case stream != nil && text == "":
				err = workers.ClearActivity(a.ctx, stream)
			case stream != nil:
				err = workers.TouchActivity(a.ctx, stream, workers.Activity{Description: &text, Provenance: &unknown})
			case text == "":
				err = store.ClearActivity(a.ctx, r.sessionID())
			default:
				err = store.Touch(a.ctx, r.sessionID(), time.Time{}, text, unknown)
			}
			if err != nil {
				log.Debug().Str("session", r.sessionID()).Err(err).Msg("Failed to update session activity")
			}
		}}
	env.Clarify = func(ctx context.Context, questions []tools.Question) (tools.Reply, error) {
		// Nobody answers a single query, so its question is never shown and the model decides (finite.go).
		if finite {
			return finiteClarify(), nil
		}
		return a.clarify(ctx, r, questions)
	}
	r.yield.Store(false)
	if !finite {
		// Synchronous runs have no background listener, so route tool notices directly into the current run.
		env.Notify = func(notice tools.Notice) error { return a.deliver(r, notice, th.author) }
	}
	env.Yield = func() bool { return r.yield.Swap(false) }
	// Release per-turn tool resources (including prior session ID if compaction created a continuation).
	began := r.sessionID()
	defer func() {
		a.tools.Ended(env, r.sessionID())
		if now := r.sessionID(); now != began {
			a.tools.Ended(env, began)
		}
	}()
	c := r.subagent()
	if c == nil {
		// Share turn initiator metadata with child subagents so user interruptions update them cleanly.
		origin := &turnOrigin{r: r}
		defer origin.end()
		ctx = context.WithValue(ctx, originKey{}, origin)
	} else {
		// Subagents inherit delegator platform/peer context, disable interactive prompts, and route background notices upstream.
		env.Platform, env.Peer, env.Delegated, env.Clarify, env.Notify = c.platform, c.peer, c.delegated(), nil, c.notice
		c.asks(&asking)
	}
	// A session whose client offered the user's own computer gets the device parameter on its device-capable tools for this turn.
	env.Device = a.tools.Device(env, r.sessionID())
	bind := func(route provider.Route) {
		if c == nil {
			r.mu.Lock()
			asking.Started, asking.Asker = r.started, r.asker
			r.mu.Unlock()
		} else {
			asking.Started, asking.Asker = c.origin.now()
		}
		env.Aux = a.helpers(r, settings, route)
		asking.Aux = env.Aux
		a.approvals.Bind(env, asking)
	}
	// Prompt user consent if a preloaded skill installs missing binaries.
	ctx = packages.WithConsent(ctx, tools.ConsentOf(env))
	// Track whether the user message was persisted (for retries) and hold resolved reference text/attachments.
	stored := false
	told, attachments := q.text, []*sessionsv1.Attachment(nil)
	// Receipt stream appends do not reopen ended sessions or bump last-activity timestamps, so handle both explicitly.
	resumed, pulsed := false, time.Time{}
	resume := func() {
		if resumed || r.writesThrough() == nil {
			return
		}
		resumed = true
		var err error
		switch {
		case session.GetEnded() == nil:
		case session.GetEndReason() == sessions.EndCompression:
			_, err = store.ReopenOrphan(a.ctx, r.sessionID())
		default:
			err = store.Reopen(a.ctx, r.sessionID())
		}
		if err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to reopen session for turn")
		}
	}
	pulse := func(force bool) {
		stream := r.writesThrough()
		if r.subagent() != nil || stream == nil || !force && time.Since(pulsed) < sessions.ActivityHeartbeat {
			return
		}
		pulsed = time.Now()
		id := r.sessionID()
		shown, err := store.Get(a.ctx, id)
		if err == nil {
			description, provenance := shown.GetActivity(), shown.GetLastActivityProvenance()
			err = workers.TouchActivity(a.ctx, stream, workers.Activity{Description: &description, Provenance: &provenance})
		}
		if err != nil {
			log.Debug().Str("session", id).Err(err).Msg("Failed to update session activity heartbeat")
		}
	}
	defer func() {
		if stored {
			pulse(true)
		}
	}()
	// row constructs the user message record for persistence.
	row := func(note string) *sessionsv1.Message {
		message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: cmp.Or(q.display, q.text), Media: q.media, PlatformId: q.platform,
			Attachments: attachments, Shown: q.chipped, DataUse: q.dataUse}
		if q.hidden {
			message.Display = "hidden"
		}
		// Render notices by kind and title, skipping heartbeats. A notice whose producer named no kind is a machinery notice (notices.go).
		if q.notice {
			message.Display, message.Shown = noticeDisplay(q.kind, q.title), q.title
		}
		if sent := strings.TrimSpace(told + "\n\n" + note); sent != message.Text {
			message.Sent = sent
		}
		// Tag the message with its ledger admission token for status queries.
		r.mu.Lock()
		if r.claimed != nil {
			message.Admission = r.claimed.admission
		}
		r.mu.Unlock()
		return message
	}
	// said returns the normalized model-facing text for a stored message.
	said := func(m *sessionsv1.Message) string {
		return strings.TrimSpace(strings.ToValidUTF8(contexts.Text(m), "�"))
	}
	ownText := ""
	// save persists the user message and captures its row boundary and UID.
	save := func(message *sessionsv1.Message) error {
		stored = true
		resume()
		if err := a.append(store, r, message); err != nil {
			return err
		}
		boundary = message.GetId()
		anchor, own = message.GetUid(), true
		ownText = said(message)
		th.row = boundary
		r.mu.Lock()
		r.turnRow = boundary
		r.mu.Unlock()
		landing()
		pulse(true)
		return nil
	}
	keep := func(note string) error {
		if q.text == "" || stored {
			return nil
		}
		return save(row(note))
	}
	// Re-resolve this turn's row ID on exit in case mid-turn compaction copied or absorbed it into a summary message.
	defer func() {
		if !own {
			return
		}
		history, err := store.Messages(context.WithoutCancel(ctx), r.sessionID(), sessions.Model)
		if err != nil {
			return
		}
		start, at := boundary, int64(0)
		for _, m := range slices.Backward(history) {
			if m.GetUid() != anchor && !slices.Contains(m.GetAbsorbed(), anchor) {
				continue
			}
			start = m.GetId()
			if m.GetUid() == anchor && m.GetRole() == sessionsv1.Role_ROLE_USER {
				view := m
				if contexts.IsSummary(m) {
					view = contexts.Unwrap(m)
				}
				if view != nil && said(view) == ownText {
					at = start
				}
			}
			break
		}
		boundary, th.row = start, at
		r.mu.Lock()
		r.turnRow = at
		r.mu.Unlock()
	}()
	// Hold paused profiles before running, persisting the message so /retry works after lifting the pause.
	if why := a.paused(r); why != "" {
		return errors.Join(keep(""), errors.New(why+" Your message was saved: send /retry once the stop is lifted."))
	}
	// A folder that is still gone after the repairs the reply started with runs nothing: the message is kept with the reason as the
	// failed reply, so a reopened chat shows why (workspace.go).
	if err := a.goneFolder(settings, env.Cwd); err != nil {
		return errors.Join(keep(""), err)
	}
	// Bind mixture-of-agents acting model and adviser hook if configured.
	if _, err := a.bindMixture(ctx, r, settings, q); err != nil {
		return errors.Join(keep(""), err)
	}
	defer a.unbindMixture(r)
	instance, route, err := a.step(ctx, r)
	// Switch to fallback chain immediately if the primary route is unroutable pre-flight.
	if err != nil && a.unroutable(ctx, r, settings, err) {
		instance, route, err = a.step(ctx, r)
	}
	if err == nil && route.Model == "" {
		err = fmt.Errorf("No model is set for %s. Pick a model with /model.", route.Provider)
	}
	if err == nil {
		err = a.uncheckpointed(settings, route)
	}
	if err != nil {
		return errors.Join(keep(""), err)
	}
	bind(route)
	th.model, th.provider = route.Model, route.Provider
	a.recordRoute(ctx, r, settings, instance, route)
	// Build system prompt against the primary route even when a fallback is currently active.
	primaryInstance, primary, err := a.routeBy(r, settings, a.requesting(ctx, r))
	if err != nil {
		primaryInstance, primary = instance, route
	}
	focus, coding := agentprompt.Focusing(settings, surface, env.Cwd)
	// Assemble tools (replacing deferred tools with tool_search when enabled) and snapshot surfaced names for surfaceNote.
	assembly := a.assemble(ctx, r, env, settings, primary, a.offered(env, focus, c))
	surfaced := make([]string, 0, len(assembly.Defs))
	for _, def := range assembly.Defs {
		surfaced = append(surfaced, def.Name)
	}
	// Pin assembled tools to the session's cached prefix.
	a.restorePin(ctx, r, store, env, &assembly)
	definitions := assembly.Definitions
	byName := map[string]tools.Def{}
	th.offered = make([]string, 0, len(assembly.Defs))
	for _, def := range assembly.Defs {
		byName[def.Name] = def
		th.offered = append(th.offered, def.Name)
	}
	shape := shaping{surface: surface, focus: focus}
	// Evaluate coding focus once at turn start (mid-turn prompt rebuilds omit it).
	starting := shape
	starting.coding = coding
	built, penv, err := a.system(ctx, r, settings, session, primaryInstance, primary, definitions, starting)
	if err != nil {
		return errors.Join(keep(""), err)
	}
	note := a.toldTools(ctx, r, store, assembly, a.skillChanges(ctx, r, store, penv, built.text))
	if q.text != "" {
		history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
		if err != nil {
			return errors.Join(keep(""), err)
		}
		// Expose helper model client to turn-start hooks (e.g. memory query generation).
		block, extra, notices := a.preLLM(auxiliary.WithClient(ctx, env.Aux), r, settings, th, history, route.Model, q.text, q.dataUse)
		if block != "" {
			// Persist hook-blocked messages as withheld (never re-queue blocked background notices) and return the hook reason.
			if err := save(a.keepWithheld(row(""))); err != nil {
				return err
			}
			th.exit = blockedExit
			return a.answer(ctx, store, r, settings, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: block})
		}
		// Forward hook notices (e.g. recalled memories) to session watchers.
		for _, notice := range notices {
			a.tell(r, notice)
		}
		// Append turn-start notes (hooks, workspace changes, session notes, live notices, LSP diagnostics, interface switch notes, skill updates, first-run greeting, and checkpoint restoration).
		notes := append(append([]string{extra, r.screenNote(), a.takeNotes(r.sessionID()), r.takeLive()},
			a.tools.Notes(ctx, r.sessionID(), time.Time{})...), a.surfaceNote(r, built, history, penv, a.pinnedTools(r), surfaced), note)
		notes = append(notes, a.firstContact(ctx, store, r, q, session, history), a.restoredNote(r, settings, session))
		note = strings.Join(slices.DeleteFunc(notes, func(n string) bool { return strings.TrimSpace(n) == "" }), "\n\n")
	}
	// Resolve @ references, aborting without persistence if references exceed the message context limit.
	if told, attachments, err = a.refer(ctx, r, settings, session, env, route, q); err != nil {
		return errors.Join(keep(note), err)
	}
	// Let tools see what the user message already carries natively, so vision does not embed an attached image a second time.
	ctx = hooks.WithMessage(ctx, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: told, Media: q.media})
	defer a.referSteers(ctx, r, settings, session, env, route)()
	// Prompt user approval before downloading a missing tokenizer for user-facing messages.
	if c == nil && q.text != "" && !q.hidden && !q.notice && a.tokenizers != nil && env.Gate != nil {
		a.tokenizers.Offer(ctx, settings, route, r.sessionID(), func(ctx context.Context, key, what, about string) error {
			return env.Gate(ctx, tools.Gate{Key: key, Description: what, Target: about})
		})
	}
	if err := keep(note); err != nil {
		return err
	}
	// Derive session titles for user turns and subagent runs, skipping hidden/notice/cron/one-shot runs.
	if q.text != "" && !q.hidden && !q.notice {
		if c != nil {
			a.subagentTitle(ctx, r, store, q.text)
		} else if surface != "cron" && !r.oneshot {
			// Chat integrations title only from typed text, excluding injected platform headers.
			display, text := q.display, q.text
			if q.typed != "" {
				display, text = "", q.typed
			}
			message, preview := titleParts(display, text)
			// A client that sent a large paste names the text the titler reads instead of it, for this turn only.
			if q.preview != "" {
				preview = q.preview
			}
			a.title(ctx, r, store, env.Aux, route, message, preview)
		}
	}
	// Switch voice-mode turns temporarily to the voice model and effort.
	if q.voice {
		a.speakTurn(ctx, r, settings, env.Aux, route, func(voice provider.Route) int {
			history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
			if err != nil {
				return 0
			}
			return requestTokens(a.priced(settings, voice), noted(settings, voice, built.messages(settings, voice, primary), history), sent(history), definitions)
		})
		defer a.endVoice(r)
	}
	guard := newGuardrails(guardLimits(settings, surface), reachable(assembly))
	batch, single := toolLimits(settings)
	limit := settings.GetInt(agentconfig.MaxTurns)
	ratio := cast.ToFloat64(settings.Get(agentconfig.BudgetWarning))
	if ratio <= 0 {
		// Fall back to registrant-supplied budget warning ratio (e.g. board workers) when unset.
		ratio = a.tools.Warns(ctx, env)
	}
	budget := settings.GetDuration(agentconfig.RunBudget)
	started := time.Now()
	var deadline time.Time
	if budget > 0 {
		deadline = started.Add(budget)
	}
	// Mark only the first request of a direct user-initiated turn as UserTurn for billing/quota tracking.
	personal := c == nil && !q.notice && !q.auto && !q.hidden
	if personal {
		turns := a.turns.Add(1)
		r.mu.Lock()
		r.userTurns = turns
		r.mu.Unlock()
	}
	// Cap step restarts (redirects/failovers) since the last successful model response.
	restartLimit := settings.GetInt(agentconfig.APIMaxRetries)
	warned, wrapped := false, false
	// Counters for stop-gate follow-ups and interim text withheld while verifying.
	verdicts, nudges, hooked, held := 0, 0, 0, 0
	// Consecutive promise-only or fragment replies nudged back to work.
	promised := 0
	// Empty-response and tool-call-claim retry state (empty.go).
	var blank blanking
	// Prevents retrying echoed compaction handoffs more than once per turn.
	echoRetried := false
	droppedCalls := 0
	interim := ""
	// Indicates the last response was held back for incoming steering guidance.
	awaiting := false
	r.mu.Lock()
	r.edited, r.unmade = nil, unmadeAnew()
	r.mu.Unlock()
	searching := a.searching(settings, byName)
	var strike vetted
	r.begin()
	// Enable automatic/first-turn speed window only for interactive user turns.
	a.beginFast(ctx, r, settings, personal)
	a.sweep(settings)
	// Measure elapsed idle duration since last session update for idle compaction checks.
	idle := time.Duration(0)
	if updated := session.GetUpdated(); updated != nil {
		idle = time.Since(updated.AsTime())
	}
	fresh := true
	// Accumulate length-truncated response parts across continuations so errors preserve partial text.
	var cont continuation
	unfin := unfinishing{cont: &cont}
	defer func() {
		// Interruptions during a model request already flush partial text via keepPartial.
		if err == nil || len(cont.parts) == 0 || th.calling {
			return
		}
		if text := strings.TrimSpace(transport.StripReasoning(cont.absorb(""))); text != "" {
			// Redact secrets before storing, running transform_llm_output hooks first on held turns so watchers never see unrewritten text.
			partial := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: terminal.RedactReply(settings, text), FinishReason: "length"}
			if th.held {
				a.transformHeld(context.WithoutCancel(ctx), settings, th, partial)
			}
			if kept := a.append(store, r, partial); kept != nil {
				log.Warn().Str("session", r.sessionID()).Err(kept).
					Msg("Failed to save partial response before turn failure")
			}
		}
	}()
	// When no user message was stored this turn, anchor history canonicalization at the latest pre-turn row.
	if !own {
		before, err := store.Messages(ctx, r.sessionID(), sessions.Model)
		if err != nil {
			return err
		}
		if len(before) > 0 {
			anchor = before[len(before)-1].GetUid()
		}
	}
	bare := bareMarker()
	for step := 0; ; step++ {
		// Handle cancellations between steps: finalize held interim answers or persist streamed partial text.
		if ctx.Err() != nil {
			if awaiting {
				th.final = cmp.Or(th.final, interim)
				return ctx.Err()
			}
			r.mu.Lock()
			shown := strings.TrimFunc(transport.StripReasoning(r.text.String()), strs.Space) != ""
			r.mu.Unlock()
			if shown && len(cont.parts) == 0 {
				th.final = a.keepPartial(ctx, store, r, settings, time.Now())
			}
			return ctx.Err()
		}
		// Record the step the reply is on and its step limit, which chat progress and the step budget read.
		r.mu.Lock()
		r.step, r.steps = step+1, limit
		r.mu.Unlock()
		if limit > 0 && step >= limit {
			if awaiting {
				// Promote the held answer when steering arrived right at the step limit.
				return a.standHeld(ctx, store, r, settings, th, interim)
			}
			if c != nil {
				c.mu.Lock()
				c.exit = "max_iterations"
				c.mu.Unlock()
			}
			if interim != "" {
				// Promote the withheld verification answer if iterations ran out before final completion.
				th.exit = fmt.Sprintf("%s(%d/%d)", agentfailure.ExitSteps, min(step, limit), limit)
				return a.standHeld(ctx, store, r, settings, th, interim)
			}
			return a.summarize(ctx, r, store, settings, env, session, built, definitions, limit, searching, deadline, anchor, own, started)
		}
		// Deliver pending redirects and steering at step boundaries (unless continuing a truncated response).
		if len(cont.parts) == 0 {
			// Apply pending redirects first, preserving any streamed partial from the interrupted request (redirect.go).
			redirected, err := a.redirected(store, r)
			if err != nil {
				return err
			}
			delivered, err := a.steered(store, r)
			if err != nil {
				return err
			}
			// Finalize held answer if pending steering was withdrawn before delivery.
			if awaiting && !delivered && !redirected {
				return a.standHeld(ctx, store, r, settings, th, interim)
			}
		}
		awaiting = false
		pulse(false)
		history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
		if err != nil {
			return err
		}
		// Resolve route once per step under the turn context, failing over if primary is unroutable pre-flight.
		instance, route, err := a.step(ctx, r)
		if err != nil && a.unroutable(ctx, r, settings, err) {
			instance, route, err = a.step(ctx, r)
		}
		if err != nil {
			return err
		}
		bind(route)
		th.model, th.provider = route.Model, route.Provider
		// Record the active route and failover reason if different from session default.
		a.recordRoute(ctx, r, settings, instance, route)
		cenv := a.contextEnv(ctx, r, settings, instance, route, env.Aux)
		engine := a.engine(r, cenv)
		env.Window = cenv.Window
		if r.rebuilt() {
			if session, err = store.Get(ctx, r.sessionID()); err != nil {
				return err
			}
			if built, _, err = a.system(ctx, r, settings, session, primaryInstance, primary, definitions, shape); err != nil {
				return err
			}
		}
		// Canonicalize pre-turn history, replay in-turn messages, and evict oldest tool-result images above the provider cap.
		messages := a.evictImages(r, r.outgoing(sent(env.Aux.Shown(ctx, a.replaying(history, anchor, own, started),
			settings.GetInt(agentconfig.ReplayImages)))))
		if engine != nil {
			messages = selected(r, engine, messages, history, cenv.Window)
		}
		// Limit chat history to recent messages if cleanup compaction could not shrink it (tidy.go).
		messages = a.bounded(settings, surface, messages)
		// Offload oversized tool outputs once per unvisited route prefix, then re-run this step cleanly.
		if offloaded := a.routeOffload(ctx, r, settings, cenv, engine, messages); !slices.Equal(offloaded, messages) {
			step--
			continue
		}
		head := noted(settings, route, built.messages(settings, route, primary), history)
		a.restoreAnchor(ctx, r, history)
		stored, anchored := r.pressure(history, head, messages, definitions)
		// Account for unpersisted request tail messages (continuation prompts and blank-retry hints).
		beyond := 0
		if extra := slices.Clone(cont.tail); len(extra) > 0 || blank.hint != "" {
			if blank.hint != "" {
				extra = append(extra, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: blank.hint})
			}
			beyond = r.pricing().estimate(extra)
		}
		tokens := stored + beyond
		// Record compaction as delegated for server-managed stateful transports.
		if engine == nil && a.transports.Holds(route) {
			trigger := "pre_api"
			if step == 0 {
				trigger = "preflight"
			}
			a.logLeft(ctx, r, settings, route, cenv.Window, tokens, trigger)
		}
		// Query exact provider token count early when the rough estimate exceeds the deferred-measurement threshold.
		if engine != nil && !anchored && engine.Defer(tokens) {
			stored, anchored = a.measured(ctx, r, settings, route, head, messages, definitions, stored)
			tokens = stored + beyond
		}
		if engine != nil {
			measure := func() int {
				current, err := store.Messages(ctx, r.sessionID(), sessions.Model)
				if err != nil {
					return tokens
				}
				return r.weigh(noted(settings, route, built.messages(settings, route, primary), current), sent(current), definitions)
			}
			var next phase
			reply := ""
			if fresh {
				fresh = false
				next, err = a.turnStart(ctx, r, settings, cenv, engine, idle, messages, tokens, anchored, measure)
			} else {
				next, reply, err = a.preAPI(ctx, r, settings, cenv, engine, messages, tokens, anchored)
			}
			switch {
			case err != nil:
				return err
			case next == finish:
				return a.ending(r, reply)
			case next == anew:
				// Reset retry/blank counters against the newly compacted context.
				blank.compacted()
				step--
				continue
			}
		}
		a.settle(r, settings)
		guide := a.counsel(ctx, r, settings, env.Aux, history)
		// Only poll for mid-flight steering when not continuing a truncated reply.
		response, route, err := a.outlast(ctx, r, settings, instance, route, deadline, len(cont.parts) == 0, func(instance provider.Instance,
			route provider.Route) *provider.Request {
			// Reset continuation state after failing over from a safety refusal.
			if r.recovery.refiled {
				r.recovery.refiled = false
				cont = continuation{}
			}
			// Convert images for route compatibility, append any retry hint, and patch empty messages.
			outgoing := append(append(append(noted(settings, route, built.messages(settings, route, primary), history), messages...), guide...), cont.tail...)
			outgoing = a.healRequest(r, settings, tailed(a.routeImages(r, route, outgoing), blank.hint))
			request := &provider.Request{
				Model:              route.Model,
				Messages:           outgoing,
				Tools:              definitions,
				Temperature:        r.actingTemperature(),
				MaxTokens:          r.recovery.takeAfford(cont.cap(r.outputCap(instance.Spec.DefaultMaxTokens))),
				Reasoning:          provider.ReasoningRequest{Effort: a.reasoningOf(ctx, settings, route, cont.effort(a.effort(r)))},
				SessionID:          r.sessionID(),
				CacheScope:         a.cacheScope(ctx, r),
				StaticSystemPrefix: built.prefix(settings, route),
				WebSearch:          searching,
				Extra:              a.requestFields(r, settings, route, engine),
				Config:             settings,
				Deadline:           deadline,
				UserTurn:           personal,
				Source:             requested,
				// Session-level system prompt, requested prompt cache tier, and warm-keep handle.
				SessionSystem: built.session(settings, route, primary),
				CacheTier:     a.cacheTier(r),
				Sending:       a.sending(r, route),
				Session:       a.hosting(r, env, store),
				// Bypass provider response caches when retrying an empty response.
				Fresh: blank.streak.Retries() > 0,
				// Collect data-use restrictions from history and outgoing messages.
				DataUse: contexts.DataUse(slices.Concat(history, outgoing)),
			}
			// Only the first request for the user's turn carries UserTurn=true.
			personal = false
			// Save request bytes for prompt-cache-aligned side questions.
			r.keepSent(request, route)
			return request
		})
		// Restart step on user redirect up to restartLimit, leaving unread redirects queued as new turns.
		if errors.Is(err, errRedirected) {
			if !th.restarts.again(restartLimit) {
				th.exit = agentfailure.ExitRedirects
				// Discard streamed text from the interrupted attempt and fence late chunks.
				r.writer.Add(1)
				r.hold.reset()
				r.restart()
				log.Warn().Str("session", r.sessionID()).Int("limit", restartLimit).
					Msg("Ended turn after exceeding redirect retry limit")
				return nil
			}
			step--
			continue
		}
		// Restart step for mid-wait steering up to restartLimit, leaving unread steering queued.
		if errors.Is(err, errSteered) {
			if !th.restarts.again(restartLimit) {
				th.exit = agentfailure.ExitRedirects
				log.Warn().Str("session", r.sessionID()).Int("limit", restartLimit).
					Msg("Ended turn after exceeding steering retry limit")
				return nil
			}
			step--
			continue
		}
		if err != nil {
			if ctx.Err() == nil && a.refuseToolImages(r, env.Aux, route, err, messages) {
				a.anchor(r, nil)
				step--
				continue
			}
			if ctx.Err() != nil || engine == nil {
				return err
			}
			outcome, reply, rerr := a.recover(ctx, r, settings, cenv, engine, err, messages, tokens)
			switch {
			case rerr != nil:
				return rerr
			case outcome == retried:
				blank.compacted()
				a.anchor(r, nil)
				step--
				continue
			case outcome == ended:
				return a.ending(r, reply)
			}
			return err
		}
		// Clear retry hint once a response succeeds.
		blank.hint = ""
		// Drop items rejected by provider replay checks from persisted history.
		a.dropCarried(ctx, store, r, route, response.Dropped)
		// Emit native compaction hook event when the provider compacts server-side state.
		if response.Compacted || a.checkpointed(response.Message) {
			count := -1
			if engine != nil {
				count = engine.Status().Compressions
			}
			a.publish(ctx, r, settings, hooks.NativeRecord(r.sessionID(), count), r.sessionID())
		}
		a.observe(r, engine, response.Usage, history)
		// Confirm any stepped-down context window after a successful reply.
		a.confirmWindow(r, route)
		c.answered()
		reply := response.Message
		// Resolve effective MaxTokens used for the request (accounting for affordability clamping).
		asked := cont.cap(r.outputCap(instance.Spec.DefaultMaxTokens))
		r.mu.Lock()
		if r.sent != nil && r.sent.request != nil && r.sent.request.MaxTokens > 0 {
			asked = r.sent.request.MaxTokens
		}
		r.mu.Unlock()
		// Treat disguised stop-reason truncations as length-truncated continuations.
		if a.cutAsStop(ctx, settings, route, response, asked, history) {
			response.FinishReason = "length"
		}
		th.finish, th.model, th.provider = response.FinishReason, route.Model, route.Provider
		cont.boost = 0
		if response.FinishReason == "length" {
			// Flush streamed output including held buffer before continuing.
			a.settleHold(r, true)
			again, err := a.truncated(ctx, store, r, settings, &cont, route, response, env.Window, asked)
			if again {
				// Length continuation stays within the same turn step.
				step--
				continue
			}
			return err
		}
		// Reset restart budget on valid model responses (excluding continuations and content_filter rejections).
		if response.FinishReason != "content_filter" {
			th.restarts.answered()
		}
		// Prepend buffered text from prior length-truncated parts.
		if len(cont.parts) > 0 {
			reply.Text = cont.absorb(reply.GetText())
		}
		// Redact configured secrets and phone numbers from reply and reasoning before inspecting or storing.
		reply.Text = terminal.RedactReply(settings, reply.GetText())
		reply.Reasoning = terminal.RedactReply(settings, reply.GetReasoning())
		// Store provider reasoning token count for accurate replay pricing.
		reply.ReasoningTokens = 0
		if usage := response.Usage; usage != nil && usage.Reasoning > 0 {
			reply.ReasoningTokens = usage.Reasoning
		}
		cont.tail, cont.calls, cont.nudges, cont.noThinking = nil, 0, 0, false
		if response.FinishReason == "content_filter" {
			// Fail over after content_filter if available without retrying the same model, otherwise surface the error.
			declined := strings.TrimSpace(response.Declined)
			refusal := &provider.APIError{Provider: route.Provider, Model: route.Model, Kind: provider.ErrContentFilter,
				Message: cmp.Or(strings.TrimSpace(reply.GetText()), strings.TrimSpace(reply.GetReasoning()), declined)}
			log.Warn().Str("session", r.sessionID()).Str("model", route.Model).Str("provider", route.Provider).Str("finish", response.FinishReason).
				Str("declined", strs.Head(declined, 500)).Msgf("Provider safety filter refused reply: %s", strs.Head(refusal.Message, 500))
			if a.fallbackLeft(r, settings) {
				a.warn(r, "The provider's safety filter refused the reply, so a fallback model takes over.")
				if a.failover(ctx, r, settings, route, refusal, safetyReason) {
					r.recovery.refiled = true
					r.restart()
					if !th.restarts.again(restartLimit) {
						th.exit = agentfailure.ExitRebuilt
						log.Warn().Str("session", r.sessionID()).Int("limit", restartLimit).
							Msg("Ended turn after exceeding fallback retry limit")
						return refusal
					}
					step--
					continue
				}
			}
			return refusal
		}
		if len(reply.GetToolCalls()) > 0 {
			// Flush buffered text before processing tool calls.
			a.settleHold(r, true)
			// Expand bundled calls, deduplicate, cap delegations, and update provider carrier blocks to match.
			calls, split := tools.Expand(reply.GetToolCalls())
			kept := capDelegations(deduplicate(calls), a.limitOf(r).children)
			dropped := map[string]bool{}
			for _, call := range calls {
				if !slices.Contains(kept, call) {
					dropped[call.GetId()] = true
				}
			}
			a.transports.Rewrite(reply, dropped, split)
			reply.ToolCalls = kept
			// Strip standalone bracketed markers (e.g. [memory]) emitted alongside tool calls.
			if bare.MatchString(strings.TrimSpace(reply.GetText())) {
				log.Warn().Str("session", r.sessionID()).Msgf("Discarding bare tool-call marker from assistant content: %s", reply.GetText())
				reply.Text = ""
			}
			// Snapshot original tool call IDs before vetting deduplicates or rewrites them.
			known := make(map[string]bool, len(kept))
			for _, call := range kept {
				known[call.GetId()] = true
			}
			vetting, results, reason := a.vet(r, env, reply, history, byName, response.FinishReason, route.Mode, &strike)
			switch vetting {
			case again:
				r.restart()
				continue
			case halted:
				// Strip all tool calls and carrier blocks when vetting halts the batch.
				a.transports.Rewrite(reply, known, nil)
				reply.ToolCalls = nil
				if reply.GetText() != "" || reply.GetReasoning() != "" {
					// Withheld turns do not surface text until hooks transform it.
					heldInterim(r, settings, th, reply)
					if err := a.append(store, r, reply); err != nil {
						return err
					}
				}
				return errors.New(reason)
			case answered:
				words := heldInterim(r, settings, th, reply)
				if err := a.append(store, r, reply); err != nil {
					return err
				}
				a.interim(ctx, settings, th, route, words)
				for _, call := range reply.GetToolCalls() {
					if err := a.append(store, r, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, ToolCallId: call.GetId(), ToolName: call.GetName(),
						Text: results[call.GetId()], Failed: true}); err != nil {
						return err
					}
				}
				continue
			}
		}
		// Prompt incomplete replies (e.g. reasoning/commentary without calls) to continue before finalizing.
		if len(reply.GetToolCalls()) == 0 && response.FinishReason == "incomplete" {
			a.settleHold(r, true)
		}
		switch next, err := a.unfinished(ctx, store, r, settings, th, &unfin, route, response, reply, history); {
		case err != nil:
			return err
		case next == unfinishedAgain:
			continue
		case next == unfinishedSwitched:
			// Grant the fallback model an extra attempt even on the last step.
			if limit > 0 && step+1 >= limit {
				step--
			}
			r.restart()
			continue
		case next == unfinishedDone && engine != nil:
			return a.finished(ctx, r, settings, cenv, engine)
		case next == unfinishedDone:
			return nil
		}
		if len(reply.GetToolCalls()) == 0 {
			// Discard echoed compaction handoffs once with a retry hint, treating a repeat echo as empty.
			if echoed(reply.GetText()) {
				a.settleHold(r, false)
				if !echoRetried {
					echoRetried = true
					log.Warn().Str("session", r.sessionID()).Msgf("Model answered with compaction handoff (%d chars), asking it to reply",
						len(reply.GetText()))
					a.tell(r, "The model repeated its compaction summary instead of answering, so asking it to reply.")
					blank.hint = echoRetryHint
					r.restart()
					continue
				}
				log.Warn().Str("session", r.sessionID()).Msg("Model repeated compaction handoff again, treating reply as empty")
				reply.Text = ""
			} else {
				a.settleHold(r, true)
			}
			// If steering arrived during generation, save this answer as interim and deliver steering on the next step.
			if r.guided() {
				reply.FinishReason = steeredReply
				if th.held {
					a.transformHeld(ctx, settings, th, reply)
				}
				if err := a.append(store, r, reply); err != nil {
					return err
				}
				interim, awaiting = cmp.Or(strings.TrimSpace(reply.GetText()), interim), true
				continue
			}
			// Handle empty replies via continuation/retry/failover before completion checks.
			switch got, err := a.blank(ctx, store, r, settings, th, &blank, route, response, reply, history); {
			case err != nil:
				return err
			case got == blankAgain:
				continue
			case got == blankSwitched:
				// Failover switches providers without consuming a turn step.
				step--
				continue
			case got == blankDone && engine != nil:
				return a.finished(ctx, r, settings, cenv, engine)
			case got == blankDone:
				return nil
			}
			// Send promise-only or fragment replies back to continue work.
			if again, err := a.sendBack(ctx, store, r, settings, th, route, reply, q.text, history, len(definitions) > 0, &promised); err != nil {
				return err
			} else if again {
				continue
			}
			// Prompt for missed tool calls up to three times if the reply claimed one without calling it.
			if again, err := a.dropped(store, r, route, response, reply, &droppedCalls); err != nil {
				return err
			} else if again {
				continue
			}
			if gate, reason := a.stopGate(ctx, r, env, settings, reply.GetText(), &verdicts, &nudges, &hooked, &held); gate != "" {
				reply.FinishReason = reason
				if th.held {
					// Apply transform_llm_output before displaying any interim text on held turns.
					a.transformHeld(ctx, settings, th, reply)
				}
				if err := a.append(store, r, reply); err != nil {
					return err
				}
				// Persist turn-scoped nudge hidden from subsequent turns.
				if err := a.append(store, r, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: gate, Display: "hidden",
					Category: scaffoldRow}); err != nil {
					return err
				}
				interim = cmp.Or(strings.TrimSpace(reply.GetText()), interim)
				continue
			}
			// Propagate exit reason and reuse flags set while handling empty replies.
			if blank.exit != "" {
				th.exit = blank.exit
			}
			th.reused = blank.reused
			if err := a.answer(ctx, store, r, settings, reply); err != nil {
				return err
			}
			if engine != nil {
				return a.finished(ctx, r, settings, cenv, engine)
			}
			return nil
		}
		// Reset blank/nudge retry counters after a tool call succeeds.
		blank.landed()
		droppedCalls = 0
		// Avoid re-emitting interim text already shown by an earlier incomplete reply.
		var words interimWords
		if repeatsUnfinished(history, reply) {
			if th.held && strings.TrimSpace(transport.StripReasoning(reply.GetText())) != "" {
				reply.Display = "withheld"
			}
		} else {
			words = heldInterim(r, settings, th, reply)
		}
		if err := a.append(store, r, reply); err != nil {
			return err
		}
		a.interim(ctx, settings, th, route, words)
		if engine != nil {
			// Prepare background compaction while tools run against the history through this assistant message.
			current, err := store.Messages(ctx, r.sessionID(), sessions.Model)
			if err != nil {
				return err
			}
			engine.Prepare(a.ctx, cenv, current, "tool-batch")
		}
		// Do not charge an iteration step if every executed tool is stepless.
		stepless := a.stepless(reply.GetToolCalls(), byName)
		// Compute next 1-based iteration count shown to budget warnings before the upcoming call.
		next := step + 2
		if stepless {
			next--
		}
		x := &executor{a: a, r: r, env: env, tools: byName, guard: guard, batch: batch, single: single, tally: &th.tally, asking: asking,
			commit: func(message *sessionsv1.Message) error { return a.append(store, r, message) },
			tail: func() string {
				// Deliver queued live notices first, followed by LSP diagnostics from batch edits.
				var notes []string
				if live := r.takeLive(); live != "" {
					notes = append(notes, live)
				}
				notes = append(notes, a.tools.Notes(ctx, r.sessionID(), time.Time{})...)
				if budget > 0 && !wrapped && time.Since(started) >= budget*4/5 {
					wrapped = true
					log.Info().Str("session", r.sessionID()).Dur("budget", budget).Dur("elapsed", time.Since(started).Round(time.Second)).
						Msg("Run budget wrap-up notice injected")
					notes = append(notes, runBudgetWrapup)
				}
				// Skip iteration budget nudges once cancelled or past the iteration limit.
				if ctx.Err() == nil && ratio > 0 && ratio <= 1 && limit > 1 && !warned && next <= limit &&
					float64(next) >= math.Min(ratio*float64(limit), float64(limit-1)) {
					warned = true
					notes = append(notes, fmt.Sprintf(budgetWarning, next, limit)+a.tools.Remind(ctx, env, next, limit))
				}
				return strings.Join(notes, "\n\n")
			}}
		// Snapshot modified projects before running the tool batch.
		a.tools.Stepped(r.sessionID())
		// Execute tool calls bound to the current model request span.
		if err := x.run(th.bind(ctx), reply.GetToolCalls()); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if halt := guard.halt; halt != nil {
			title := a.toolTitle(halt.tool)
			a.tell(r, haltNotice(*halt, title))
			th.exit = "guardrail_halt"
			// Store the guardrail verdict on the turn claim before ending.
			r.mu.Lock()
			if claim := r.claimed; claim != nil {
				claim.kept.guardrail = guardrailOf(halt)
			}
			r.mu.Unlock()
			return a.answer(ctx, store, r, settings, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: haltReply(*halt, title)})
		}
		if stepless {
			step--
		}
		if engine != nil {
			current, err := store.Messages(ctx, r.sessionID(), sessions.Model)
			if err != nil {
				return err
			}
			pressure, _ := r.pressure(current, noted(settings, route, built.messages(settings, route, primary), current), sent(current), definitions)
			if reply, err := a.postTool(ctx, r, settings, cenv, engine, pressure); err != nil {
				return err
			} else if reply != "" {
				return a.ending(r, reply)
			}
		}
		// Record liveness progress after tool results are persisted.
		r.touch(fmt.Sprintf("tool results posted, continuing iteration #%d", th.calls))
	}
}

// safetyReason describes failover triggered by a provider safety filter refusal.
const safetyReason = "the provider's safety filter refused the request"

// refusedNoticeName is the i18n catalog key and English fallback for content-filter refusal notices.
const (
	refusedNoticeName = "notice:content_refused:text"
	refusedNotice     = "The provider's safety filter refused this message, so the model no longer sees it. Try a different request."
)

// safetyRefusal reports whether err is a content-filter APIError.
func safetyRefusal(err error) bool {
	failure, ok := errors.AsType[*provider.APIError](err)
	return ok && failure.Kind == provider.ErrContentFilter
}

// safetyFallback reports whether err should trigger content-filter failover when no explicit Fallback policy is set.
func safetyFallback(err error) bool {
	failure, ok := errors.AsType[*provider.APIError](err)
	return ok && failure.Kind == provider.ErrContentFilter && failure.Fallback == nil
}

// retainRefused removes a rejected turn starting at boundary from model history while keeping the user message visible with notice,
// broadcasts the updated transcript to watchers, and returns failure annotated with told if removal succeeded.
func (a *Agent) retainRefused(ctx context.Context, store sessions.Store, r *run, boundary int64, failure error, notice,
	told string) error {
	id := r.sessionID()
	r.writing.Lock()
	defer r.writing.Unlock()
	// Diff against the pre-removal display list, or rewind completely if unreadable.
	before, err := store.Messages(a.ctx, id, sessions.Display)
	unread := err != nil
	if unread {
		log.Debug().Str("session", id).Err(err).Msg("Failed to read displayed messages before retaining refused turn")
	}
	retained, err := store.RetainRefused(a.ctx, id, boundary, notice)
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to retain refused turn")
		return failure
	}
	if !retained {
		return failure
	}
	// A message an outage holds must not land after the refused turn was taken back (outage.go).
	a.forgetHeld(r)
	failure = fmt.Errorf("%w\n%s", failure, told)
	after, err := store.Messages(a.ctx, id, sessions.Display)
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to read displayed messages after retaining refused turn")
		return failure
	}
	// The removed turn may have written the task list, so it is read again for the watchers (shown.go).
	listed, read := a.todosStored(a.ctx, store, id)
	r.mu.Lock()
	defer r.mu.Unlock()
	kept := 0
	for !unread && kept < len(before) && kept < len(after) && before[kept].GetId() == after[kept].GetId() {
		kept++
	}
	if unread || kept < len(before) {
		r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Rewind{Rewind: &agentv1.Rewind{Messages: uint32(kept)}}})
	}
	for i := range kept {
		if !proto.Equal(before[i], after[i]) {
			r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Changed{Changed: a.showMessage(a.config.In(r.profile), after[i])}})
		}
	}
	for _, message := range after[kept:] {
		r.publish(messageEvent(a.showMessage(a.config.In(r.profile), message)))
	}
	// Clear notices emitted during the removed turn past the last visible row.
	last := int64(0)
	if n := len(after); n > 0 {
		last = after[n-1].GetId()
	}
	r.forget(last)
	r.relist(listed, read)
	return failure
}

// standHeld promotes the held interim reply to the turn's final answer, applying transform_llm_output hooks if not already transformed,
// appending failed-edit footnotes, and replacing or appending the transcript row cleanly.
func (a *Agent) standHeld(ctx context.Context, store sessions.Store, r *run, settings *config.Config, th *turning, interim string) error {
	if interim == "" {
		return nil
	}
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		return err
	}
	// Ignore turn-scoped scaffold nudges when finding the last real transcript row.
	var last *sessionsv1.Message
	for _, m := range slices.Backward(history) {
		if m.GetCategory() != scaffoldRow {
			last = m
			break
		}
	}
	answer := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: interim}
	th.final = interim
	if !th.held {
		original, changed := a.transform(ctx, settings, answer)
		r.mu.Lock()
		if c := r.claimed; c != nil {
			c.kept.transformed, c.kept.original = changed, original
		}
		r.mu.Unlock()
	}
	if last == nil || last.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || len(last.GetToolCalls()) > 0 || strings.TrimSpace(last.GetText()) != interim {
		a.footed(ctx, r, settings, answer)
		return a.append(store, r, answer)
	}
	if answer.GetText() != interim {
		// Preserve original model text in Sent when hooks rewrite displayed text.
		rewritten := contexts.Copy(last)
		rewritten.Text, rewritten.Sent = answer.GetText(), cmp.Or(last.GetSent(), last.GetText())
		rewritten.Id, rewritten.Uid, rewritten.Version, rewritten.Time, rewritten.Restored = 0, "", "", nil, false
		if err := a.append(store, r, rewritten); err != nil {
			return err
		}
		if err := a.retire(store, r, last); err != nil {
			return err
		}
	}
	// Attach failed-edit footnotes after updating the stored row.
	a.footed(ctx, r, settings, answer)
	return nil
}

// summarize requests a tool-free final summary when a turn reaches its step limit and stores it as the turn response.
func (a *Agent) summarize(ctx context.Context, r *run, store sessions.Store, settings *config.Config, env *tools.Env, session *sessionsv1.Session,
	built *system, definitions []map[string]any, limit int, searching string, deadline time.Time, anchor string, own bool,
	started time.Time) error {
	// Report the effective step limit (subagent limit for subagents).
	a.tell(r, fmt.Sprintf("The reply stopped at its limit of %s. Send a message to continue.", strs.Count(limit, "step")))
	if th := turningOf(ctx); th != nil {
		// Do not charge this final summary call against the step budget (logExit).
		r.mu.Lock()
		used := min(r.step, limit)
		r.mu.Unlock()
		th.exit = fmt.Sprintf("%s(%d/%d)", agentfailure.ExitSteps, used, limit)
	}
	if err := a.append(store, r, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: summaryRequest, Display: "hidden"}); err != nil {
		return err
	}
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		return err
	}
	instance, route, err := a.step(ctx, r)
	// Switch to fallback chain immediately if primary route is unroutable.
	if err != nil && a.unroutable(ctx, r, settings, err) {
		instance, route, err = a.step(ctx, r)
	}
	if err != nil {
		return err
	}
	a.recordRoute(ctx, r, settings, instance, route)
	_, primary, err := a.routeBy(r, settings, a.requesting(ctx, r))
	if err != nil {
		primary = route
	}
	// Replay history with image eviction, context selection, and chat truncation bounds.
	cenv := a.contextEnv(ctx, r, settings, instance, route, env.Aux)
	engine := a.engine(r, cenv)
	messages := a.evictImages(r, r.outgoing(sent(env.Aux.Shown(ctx, a.replaying(history, anchor, own, started),
		settings.GetInt(agentconfig.ReplayImages)))))
	if engine != nil {
		messages = selected(r, engine, messages, history, cenv.Window)
	}
	messages = a.bounded(settings, platformOf(session), messages)
	text := ""
	for range 2 {
		response, _, err := a.outlast(ctx, r, settings, instance, route, deadline, false, func(instance provider.Instance,
			route provider.Route) *provider.Request {
			// Omit tool definitions on Responses/Messages APIs and keep pinned tools on Chat Completions.
			offer := definitions
			if route.Mode == provider.ModeCodexResponses || route.Mode == provider.ModeAnthropicMessages {
				offer = nil
			}
			outgoing := a.healRequest(r, settings, a.routeImages(r, route, append(noted(settings, route, built.messages(settings, route, primary), history), messages...)))
			return &provider.Request{Model: route.Model, Messages: outgoing, Tools: offer,
				Temperature: r.actingTemperature(), MaxTokens: r.recovery.takeAfford(r.outputCap(instance.Spec.DefaultMaxTokens)),
				Reasoning: provider.ReasoningRequest{Effort: a.reasoningOf(ctx, settings, route, a.effort(r))}, SessionID: r.sessionID(), CacheScope: a.cacheScope(ctx, r),
				StaticSystemPrefix: built.prefix(settings, route), WebSearch: searching, Extra: a.requestFields(r, settings, route, engine), Config: settings,
				Deadline: deadline, Source: a.requestSource(ctx, store, session), SessionSystem: built.session(settings, route, primary), CacheTier: a.cacheTier(r),
				Sending: a.sending(r, route), Session: a.hosting(r, env, store), DataUse: contexts.DataUse(slices.Concat(history, outgoing))}
		})
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Failed to get summary response")
			text = ""
			break
		}
		if text = strings.TrimSpace(transport.StripReasoning(response.Message.GetText())); text != "" {
			break
		}
	}
	// Fall back to a hidden failure marker if summary generation failed.
	reply := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: terminal.RedactReply(settings, text)}
	if text == "" {
		reply.Text, reply.Display = agentfailure.Site(agentfailure.NoSummary, agentfailure.Fields{Limit: limit}), "hidden"
	}
	return a.answer(ctx, store, r, settings, reply)
}

// replaying canonicalizes pre-turn messages (identified by anchor UID) and leaves current-turn messages as written.
func (a *Agent) replaying(history []*sessionsv1.Message, anchor string, own bool, started time.Time) []*sessionsv1.Message {
	split := 0
	if at := slices.IndexFunc(history, func(m *sessionsv1.Message) bool { return m.GetUid() == anchor }); anchor != "" && at >= 0 {
		split = at
		if !own {
			split++
		}
	}
	return slices.Concat(contexts.Canonical(history[:split:split], a.effectOf, started), history[split:])
}

// checkpointed reports whether reply carries a transport-level compaction checkpoint.
func (a *Agent) checkpointed(reply *sessionsv1.Message) bool {
	for key, carrier := range reply.GetCarriers() {
		if a.transports.Shedder(key, carrier) != nil {
			return true
		}
	}
	return false
}

// sent prepares messages for the model by resolving Sent text, clearing Withheld text from hook-blocked messages,
// and excluding scaffold nudges from previous turns.
func sent(messages []*sessionsv1.Message) []*sessionsv1.Message {
	// Locate the latest user message that is neither a scaffold nudge nor a steering injection.
	start := -1
	for i, m := range slices.Backward(messages) {
		if m.GetRole() == sessionsv1.Role_ROLE_USER && m.GetCategory() != scaffoldRow && m.GetDisplay() != "steer" {
			start = i
			break
		}
	}
	out := make([]*sessionsv1.Message, 0, len(messages))
	for i, m := range messages {
		if i < start && m.GetCategory() == scaffoldRow {
			continue
		}
		if text := contexts.Text(m); text != m.GetText() || m.GetWithheld() != "" {
			copied := proto.CloneOf(m)
			copied.Text, copied.Withheld = text, ""
			m = copied
		}
		out = append(out, m)
	}
	return out
}

// stepless reports whether every offered tool call in calls is marked Stepless (returns false if none executed).
func (a *Agent) stepless(calls []*sessionsv1.ToolCall, offered map[string]tools.Def) bool {
	ran := 0
	for _, call := range calls {
		if _, ok := offered[call.GetName()]; !ok {
			continue
		}
		name, _ := tools.Called(call.GetName(), call.GetArguments())
		if def, ok := a.tools.Def(name); !ok || !def.Stepless {
			return false
		}
		ran++
	}
	return ran > 0
}

// repeatsUnfinished reports whether reply's visible text matches the immediately preceding incomplete assistant row.
func repeatsUnfinished(history []*sessionsv1.Message, reply *sessionsv1.Message) bool {
	if len(history) == 0 {
		return false
	}
	last, seen := history[len(history)-1], unfinishedText(reply)
	return seen != "" && last.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && last.GetFinishReason() == "incomplete" && unfinishedText(last) == seen
}

// sentText returns the model-facing text of m, falling back to m.Text.
func sentText(m *sessionsv1.Message) string {
	return cmp.Or(m.GetSent(), m.GetText())
}

// offered filters tools offered to the session by coding focus posture and subagent constraints.
func (a *Agent) offered(env *tools.Env, focus bool, c *child) []tools.Def {
	var out []tools.Def
	for _, def := range a.tools.Offered(env) {
		if focus && def.Unfocused || c != nil && !c.offers(def) {
			continue
		}
		out = append(out, def)
	}
	return out
}

// capDelegations truncates excess delegate_task calls beyond limit while preserving all other calls in order.
func capDelegations(calls []*sessionsv1.ToolCall, limit int) []*sessionsv1.ToolCall {
	count := 0
	for _, call := range calls {
		if call.GetName() == "delegate_task" {
			count++
		}
	}
	if count <= limit {
		return calls
	}
	kept, out := 0, make([]*sessionsv1.ToolCall, 0, len(calls))
	for _, call := range calls {
		if call.GetName() == "delegate_task" {
			if kept >= limit {
				continue
			}
			kept++
		}
		out = append(out, call)
	}
	log.Warn().Msgf("Truncated %s to enforce max_concurrent_children=%d limit", strs.Count(count-limit, "excess delegate_task call"), limit)
	return out
}

// stopGate evaluates registrant Holder checks, late LSP diagnostics, unverified edits, and pre_verify hooks before ending a turn,
// returning a follow-up prompt and interim finish reason if the turn must continue.
func (a *Agent) stopGate(ctx context.Context, r *run, env *tools.Env, settings *config.Config, final string,
	verdicts, nudges, hooked, held *int) (string, string) {
	_, route, _ := a.currentBy(r, a.viewing(r))
	if gate := a.tools.Hold(ctx, env, tools.Ending{Session: r.sessionID(), Platform: env.Platform, Model: route.Model, Attempt: *held, DataUse: turningOf(ctx).dataUse(),
		Final: final}); gate != "" {
		*held++
		log.Debug().Str("session", r.sessionID()).Msgf("turn held open (attempt %d)", *held)
		return gate, heldOpen
	}
	if *verdicts < lateVerdictRounds {
		if notes := a.tools.Notes(ctx, r.sessionID(), time.Now().Add(lateVerdictWait)); len(notes) > 0 {
			*verdicts++
			log.Debug().Str("session", r.sessionID()).Msgf("late LSP verdicts delivered before the final answer (%d)", *verdicts)
			return lateVerdicts + "\n\n" + strings.Join(notes, "\n\n"), verificationRequired
		}
	}
	r.mu.Lock()
	edited := slices.Sorted(slices.Values(r.edited))
	r.mu.Unlock()
	// Skip verification nudges when nothing was edited or the reply ends with a question for the user.
	if len(edited) == 0 || asksPerson(final) {
		return "", ""
	}
	if *nudges < a.tools.Rechecks(env) {
		if nudge := a.tools.Unverified(env, r.sessionID(), edited); nudge != "" {
			*nudges++
			log.Debug().Str("session", r.sessionID()).Msgf("verification stop-loop nudge issued (attempt %d)", *nudges)
			a.nudged(r, NudgeVerify)
			return nudge, verificationRequired
		}
	}
	nudge := a.tools.Continue(ctx, env, tools.Ending{Session: r.sessionID(), Platform: env.Platform, Model: route.Model,
		Coding: agentprompt.Coding(settings, env.Platform, env.Cwd), Attempt: *hooked, Final: final, Changed: edited, DataUse: turningOf(ctx).dataUse()})
	if nudge == "" {
		return "", ""
	}
	*hooked++
	log.Debug().Str("session", r.sessionID()).Msgf("pre_verify nudge issued (attempt %d)", *hooked)
	a.nudged(r, NudgeHook)
	return nudge, verifyHookContinue
}

// asksPerson reports whether the final line of text (excluding trailing closing punctuation) ends with a question mark.
func asksPerson(final string) bool {
	lines := strings.Split(strings.TrimSpace(transport.StripReasoning(final)), "\n")
	last := strings.TrimRight(strings.TrimSpace(lines[len(lines)-1]), "*_`\"')]” ")
	return strings.HasSuffix(last, "?") || strings.HasSuffix(last, "？")
}

// searching returns the native web search backend name if the turn offers web_search and an active search backend supports it.
func (a *Agent) searching(settings *config.Config, offered map[string]tools.Def) string {
	if _, ok := offered["web_search"]; !ok || a.web == nil {
		return ""
	}
	backend, ok := a.web.Active(settings, web.Searching)
	if !ok {
		return ""
	}
	return backend.Name
}

// platformOf returns the surface a session runs on, for prompt hints, or surface.Unstated for a session that records none.
func platformOf(session *sessionsv1.Session) string {
	return cmp.Or(surfaceOf(session), surface.Unstated)
}

// skillChanges returns a note summarizing skill changes since the session's system prompt was built.
func (a *Agent) skillChanges(ctx context.Context, r *run, store sessions.Store, env *prompt.Env, system string) string {
	if a.skills == nil {
		return ""
	}
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		return ""
	}
	var said []string
	for _, m := range history {
		if m.GetRole() == sessionsv1.Role_ROLE_USER {
			said = append(said, cmp.Or(m.GetSent(), m.GetText()))
		}
	}
	return a.skills.Changes(ctx, env, system, said)
}

// viewed reports whether any approval-capable client is attached to r.
func (a *Agent) viewed(r *run) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.life.clients) > 0 && a.answerable(r, server.RequestApproval)
}

// turnOrigin captures the turn initiator metadata shared with child subagents, preserving the ending snapshot once the turn finishes.
type turnOrigin struct {
	// Owning root run with the mutex protecting these fields.
	r       *run
	started string
	asker   approvals.Asker
	ended   bool
}

type originKey struct{}

// now returns the current or final initiator metadata for o.
func (o *turnOrigin) now() (string, approvals.Asker) {
	if o == nil {
		return "", approvals.Asker{}
	}
	o.r.mu.Lock()
	defer o.r.mu.Unlock()
	if !o.ended {
		o.started, o.asker = o.r.started, o.r.asker
	}
	return o.started, o.asker
}

// end freezes the initiator metadata before the run accepts the next turn.
func (o *turnOrigin) end() {
	o.r.mu.Lock()
	defer o.r.mu.Unlock()
	o.started, o.asker, o.ended = o.r.started, o.r.asker, true
}

// originOf resolves the turnOrigin inherited by subagents delegated from ctx and parent.
func originOf(ctx context.Context, parent *run) *turnOrigin {
	if above := parent.subagent(); above != nil {
		return above.origin
	}
	if o, ok := ctx.Value(originKey{}).(*turnOrigin); ok && o != nil && o.r == parent {
		return o
	}
	parent.mu.Lock()
	defer parent.mu.Unlock()
	return &turnOrigin{r: parent, started: parent.started, asker: parent.asker, ended: true}
}

// writesThrough returns the active receipt stream if bound to r's current session, or nil for direct store writes.
func (r *run) writesThrough() *workers.Stream {
	stream := r.receipts()
	if stream == nil || stream.At().Session != r.sessionID() {
		return nil
	}
	return stream
}

// writesThroughOn returns the active receipt stream if r currently runs session, or nil otherwise.
func (r *run) writesThroughOn(session string) *workers.Stream {
	if session != r.sessionID() {
		return nil
	}
	return r.writesThrough()
}

// receipted executes a write on stream, re-adopting a newer process epoch on ErrStaleEpoch and retrying or reporting blind commit.
func receipted[T any](ctx context.Context, store sessions.Store, stream *workers.Stream, write func() (T, error)) (out T, blind bool,
	err error) {
	out, err = write()
	if err == nil || !errors.Is(err, fault.ErrStaleEpoch) {
		return out, false, err
	}
	epoch, failure := ledgerEpoch(ctx, store)
	if failure != nil {
		return out, false, err
	}
	if _, moved := stream.Adopt(ctx, epoch); moved != nil {
		return out, false, moved
	}
	if _, waited := errors.AsType[*workers.Stopped](err); waited {
		out, err = write()
		return out, false, err
	}
	return out, true, nil
}

// persist appends message to the session via the active receipt stream (fenced by the turn lease) or directly to store.
func (a *Agent) persist(store sessions.Store, r *run, message *sessionsv1.Message) error {
	id := r.sessionID()
	stream := r.writesThrough()
	// Rows the transcript backlog still holds are older than message, so message queues behind them instead of overtaking them through
	// the worker stream (outage.go).
	if stream == nil || a.heldBack(store, r, id) {
		return a.appendHeld(a.ctx, store, r, id, message)
	}
	// Assign a UID upfront so blind writes can still be matched in history.
	minted := message.GetUid() == ""
	if minted {
		message.Uid = strs.Random(16)
	}
	// Send a fresh row copy without persisted IDs or version fields.
	row := proto.CloneOf(message)
	row.Id, row.Version, row.Restored = 0, "", false
	var holder *string
	r.mu.Lock()
	if r.lease != nil {
		holder = &r.lease.holder
	}
	r.mu.Unlock()
	result, blind, err := receipted(a.ctx, store, stream, func() (workers.AppendResult, error) {
		return workers.AppendTranscript(a.ctx, stream, []*sessionsv1.Message{row}, holder)
	})
	if err != nil {
		if minted {
			message.Uid = ""
		}
		return err
	}
	// Sanitize text fields as valid UTF-8 to match store.Append behavior.
	for _, text := range []*string{&message.ToolCallId, &message.ToolName, &message.FinishReason, &message.Reasoning, &message.Sent,
		&message.Display, &message.PlatformId, &message.Shown, &message.Withheld, &message.Category} {
		*text = strings.ToValidUTF8(*text, "�")
	}
	for _, texts := range [][]string{message.GetDataUse(), message.GetCommentary()} {
		for i, text := range texts {
			texts[i] = strings.ToValidUTF8(text, "�")
		}
	}
	if !blind && len(result.Annotations) == 1 && result.Annotations[0].Row != nil {
		annotate(message, result.Annotations[0])
		return nil
	}
	history, err := store.Messages(a.ctx, id, sessions.Model)
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to read stored message row metadata")
		return nil
	}
	for _, kept := range slices.Backward(history) {
		if kept.GetUid() != message.GetUid() {
			continue
		}
		message.Id, message.Time, message.Version, message.ToolCallUid = kept.GetId(), kept.GetTime(), kept.GetVersion(), kept.GetToolCallUid()
		for i, call := range message.GetToolCalls() {
			if i < len(kept.GetToolCalls()) && call != nil {
				call.Uid = kept.GetToolCalls()[i].GetUid()
			}
		}
		break
	}
	return nil
}

// annotate populates row ID, timestamp, snapshot version, UID, and tool-call UIDs on message from a receipt stream write.
func annotate(message *sessionsv1.Message, note workers.Annotation) {
	message.Id = *note.Row
	if note.At != nil {
		whole, fraction := math.Modf(*note.At)
		message.Time = timestamppb.New(time.Unix(int64(whole), int64(math.Round(fraction*1e9))))
	}
	message.Version = note.Snapshot
	if note.UID != "" {
		message.Uid = note.UID
	}
	if note.CallUID != "" {
		message.ToolCallUid = note.CallUID
	}
	taken := map[string]int{}
	for _, call := range message.GetToolCalls() {
		uids := note.CallUIDs[call.GetId()]
		if call == nil || len(uids) == 0 {
			continue
		}
		call.Uid = uids[min(taken[call.GetId()], len(uids)-1)]
		taken[call.GetId()]++
	}
}
