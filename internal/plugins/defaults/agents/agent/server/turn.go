package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/packages"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/internal/web"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Message waiting its turn
type queued struct {
	// What the model is sent
	text string
	// What the user typed, which the session's title and transcript show in its place. The text when empty
	display string
	// Compression the user asked for, run in place of a turn. nil for a message
	compact *compactJob
	// Images the message hands the model, such as those a subagent's task must see
	media []*sessionsv1.Media
	// Id the chat app the user wrote in knows the message by, which a message they take back there is found by. Empty for one typed in a
	// window
	platform string
	// A notice the session was given, such as a background result, rather than a message the user sent
	notice bool
	// The user spoke the message in voice mode, so its turn runs on the voice mode model
	voice bool
	// Record of the message in the store until its turn settles, empty for one never recorded
	admission string
	// Kept from the transcript the user sees, such as the prompt that continues a standing goal
	hidden bool
	// Goes on toward the session's standing goal, so a goal paused, cleared or set again takes it out of the queue
	goal bool
	// Mixture of agents preset this message alone goes through, as /moa asks. Empty for the session's own
	mixture string
	// Wraps the context the turn runs in, such as a review's, which the memory tool reads. nil for none
	scope func(context.Context) context.Context
	// Order among what the session was sent, and the id the queue names the message by
	seq int
	// Sent by a run nobody types into, such as a loop or a webhook, rather than by the user. And what that run hears of its turn, nil for
	// none
	auto   bool
	ticket *ticket
	// What the run that sent it asks of its turn alone, in a session the run did not make. nil for none
	wants *wants
	// The message as the user typed it with long pastes folded into chips, which the transcript draws it from. Empty when it is the text
	chipped string
	// Its record in the store was settled as it left a run that was let go of, and the run it goes to records it again
	carried bool
	// It left a run that was let go of only because nothing kept that run, so it goes in its turn in the next run, held for nobody
	idle bool
	// Background delegation whose result it tells, which the ledger takes back when the session is let go of before it was read. Empty for
	// any other message
	owed string
	// title is the line that the queue lists a background result by while it waits there for the user (late).
	title string
	// late marks a background result that does not start a reply on its own: it waits in the queue until the user sends a message or sends
	// the queue (release), because it came too late or too often to go automatically, or because its reply failed before the session stored
	// it.
	late bool
	// Who the message is admitted for, the id it is admitted under and the member check of a room it is admitted behind, as the run
	// that sent it gives them. Zero for a message a person sent
	principal authority.Principal
	request   string
	hosted    authority.MemberGuard
	// What started the turn when icebath started it (approvals.Started*), empty for a person's turn
	started string
	// Person whose chat message started the turn, zero otherwise
	asker approvals.Asker
	// True when submitted from a window while an attached window can answer prompts
	viewer bool
	// Who wrote the message and in what words besides its text, as the entrance that took it names them. Zero when nothing named an author
	byline
	// A notice icebath raised about its own state, which the windows may hide. A notice that resumes the agent that delegated, and one
	// that wakes it
	diagnostic, resumes, wakes bool
	// Kind of the notice, which says how the transcript shows it, and the key that names it among the notices of its kind
	kind, key string
	// Heartbeat of a background process the notice tells, nil for any other
	beat *tools.Beat
	// Data use limits of what the notice tells, such as the work of subagents, which its row keeps
	dataUse []string
}

// The message with the record the store keeps of it
func (q queued) admitted(admission string) queued {
	q.admission = admission
	return q
}

// Notices appended once to the last tool result before the next model call
const (
	budgetWarning = "[SYSTEM NOTICE: iteration budget checkpoint] You have used %d of %d iterations. Checkpoint durable progress now, then " +
		"continue the task. Do not stop solely because of this warning."
	runBudgetWrapup = "[SYSTEM NOTICE: run time budget nearly exhausted] Run time budget nearly exhausted. Stop new discovery/verification work " +
		"now. Produce the required final deliverable (answer/JSON/summary) from the state you already have, completing only mandatory writes."
	// Asked of the model once the step limit is reached, and given when it can't answer
	summaryRequest = "You've reached the maximum number of tool-calling iterations allowed. Please provide a final response summarizing what " +
		"you've found and accomplished so far, without calling any more tools."
	// Told the model whose reply ended with neither an answer nor a tool call, such as one of reasoning alone, and how many times in a turn
	unfinishedNudge = "[System: Your previous response never gave a visible answer or a tool call. Do not keep thinking. Give your final " +
		"answer as plain text now, or make the tool call you were planning.]"
	unfinishedRetries = 3
	// Told the model with the problems a language server found in its edits after their results had returned, before it gives its answer
	lateVerdicts = "[System note: the language server reported problems in files you edited this turn, after those tool results had returned. " +
		"Fix them if they are real, then give your final answer.]"
)

const (
	// Times a turn goes on to answer late language server verdicts, and how long it waits for those still coming before it ends
	lateVerdictRounds = 3
	lateVerdictWait   = 5 * time.Second
	// Finish reason of an answer kept as interim while the turn goes on to check its work
	verificationRequired = "verification_required"
	// Finish reason of an answer kept as interim while a registrant holds the turn open until the session did what its work owes
	heldOpen = "terminal_required"
	// Finish reason of an answer kept as interim while a hook sends the turn back to check its work
	verifyHookContinue = "verify_hook_continue"
)

// Content of a reply with calls that is only a bracketed marker, such as [memory], which the model writes beside a call as scaffolding
var bareMarker = regexp.MustCompile(`^\[[A-Za-z_][A-Za-z0-9_.-]*\]$`)

// One turn: the message stored, then model calls and their tool calls in turn until the model answers without tools, the step limit is
// reached, the guardrails stop a loop or the user stops the reply. The tools offered are pinned when the turn starts, so they stay the
// same for all of its calls
func (a *Agent) turn(ctx context.Context, r *run, q queued) (err error) {
	// The prompt cache's turn ends last, once, and only for a turn that started it
	cacheTurn := false
	defer func() {
		if cacheTurn {
			a.cacheTurnEnd(r)
		}
	}()
	// The forks the session's extensions run in the background end as its next turn starts, before the turn writes anything (forks.go)
	a.fenceForks(r)
	// A background result that the turn ends without storing in the session waits in the queue again, so a failed turn never loses it
	landed := false
	if q.owed != "" {
		defer func() {
			if !landed {
				a.holdBack(r, q)
			}
		}()
	}
	// landing records that the session has the background result, which nothing offers again after that
	landing := func() {
		if q.owed != "" && !landed {
			landed = true
			a.async.told(q.owed)
		}
	}
	store, err := a.store()
	if err != nil {
		return err
	}
	// The row of the message that started the turn, 0 while the turn stored none. A turn the provider's safety filter refused leaves what the
	// model reads from that row on once the turn's hooks heard how it ended, so the part of a reply kept as the turn failed leaves with it
	boundary := int64(0)
	// The row the history Canonical cleans ends at: the turn's own message, left out, or the newest row from before a turn that stored none
	anchor, own := "", false
	defer func() {
		safety := safetyRefusal(err)
		if !safety && !a.oversized(r, err) {
			return
		}
		// A live turn lease refuses the rewind that takes the refused turn out, the turn's own too, so the turn lets go of its lease
		// first, as upstream retains a refused turn once its lease is released. The release at the end of enter then does nothing
		r.mu.Lock()
		lease := r.lease
		r.mu.Unlock()
		lease.release()
		if safety {
			err = a.retainRefused(ctx, store, r, boundary, err, lang.Of(a.speaking(ctx, r)).Copy(refusedNoticeName, refusedNotice),
				"That message was taken out of the conversation, so the session is not stuck: ask something else to go on. If a later "+
					"message is refused too, start a new session with /new.")
			return
		}
		err = a.retainRefused(ctx, store, r, boundary, err, oversizedNotice,
			"That message was left out of the conversation, so the session does not grow past what the model takes. Run /compress or "+
				"start a new session with /new.")
	}()
	session, err := store.Get(ctx, r.sessionID())
	if err != nil {
		return err
	}
	r.reread(session)
	a.restore(ctx, r)
	// A session fixed while no provider could be found has the provider fixed that this turn finds, never looked for again
	a.fixLate(ctx, r)
	// A model the user picked for their next reply alone holds for a reply they started, the session's own coming back as it ends
	if a.takeOnce(ctx, r, r.subagent() == nil && !q.notice && !q.auto && !q.hidden) {
		defer a.endOnce(ctx, r)
	}
	settings := a.settings(r)
	// A switch to a fallback model that a turn icebath started held back is shown as a turn a person sent starts (fallback.go)
	a.discloseFallback(ctx, r, settings, q)
	// Every turn holds the prompt cache's edge off until it ends, and a person's chat that paused past its cache moves to the longer one
	a.cacheTurnStart(r)
	cacheTurn = true
	surface := platformOf(session)
	// Whatever fires inside the turn names it. Its hooks hear how it ended, however it ended
	ctx, th := a.beginTurn(ctx, r, settings, session, surface, cmp.Or(q.display, q.text))
	defer func() { a.endTurn(ctx, r, settings, th, err) }()
	th.author, th.notice = q.author, q.notice
	th.source = surfaceOf(session)
	muted := q.diagnostic && a.quiet(settings, session)
	r.mu.Lock()
	r.turnID, r.turnRow = th.ID, 0
	// A turn that answers a warning the session's surface hides shows nothing of itself until work told its end (muted.go)
	r.muted = muted
	r.mu.Unlock()
	env := &tools.Env{Cwd: session.GetDirectory(), Config: settings, OneShot: r.oneshot, Client: r.shell(), Platform: surface,
		Peer: session.GetPeer()}
	// The tools hear who wrote the message the turn answers, and record the checkouts their calls worked in (worktrees.go)
	env.Author = th.author
	env.Notice = th.notice
	env.Worked = a.worked(r, env.Cwd)
	if a.terminal != nil {
		env.Visible = func(host string) string { return a.terminal.Visible(settings, host) }
	}
	finite := r.finite.Load()
	r.mu.Lock()
	turnStarted, turnAsker, turnViewer := r.started, r.asker, r.viewer
	r.mu.Unlock()
	asking := approvals.Context{Session: r.sessionID(), Config: settings, Source: surfaceOf(session), Finite: finite, Launched: r.launched.Load(),
		Started: turnStarted, Asker: turnAsker, Viewer: turnViewer, Viewing: r.viewed, Fork: forkContext(ctx), Activity: func(text string) {
			// While the run writes through a receipt stream, what the session waits on is a write of that stream, fenced with the turn's
			// other writes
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
				log.Debug().Str("session", r.sessionID()).Err(err).Msg("Could not record what the session waits on")
			}
		}}
	env.Clarify = func(ctx context.Context, questions []tools.Question) (tools.Reply, error) {
		return a.clarify(ctx, r, questions)
	}
	r.yield.Store(false)
	if !finite {
		// A turn its client waits for alone has nobody to hear of work that ends after it, which so stays inside it
		env.Notify = func(notice tools.Notice) error { return a.deliver(r, notice) }
	}
	env.Yield = func() bool { return r.yield.Swap(false) }
	// What the tools keep for one turn only, such as a browser, is let go however the turn ends, under the session it began on too when a
	// compression moved the conversation on
	began := r.sessionID()
	defer func() {
		a.tools.Ended(env, r.sessionID())
		if now := r.sessionID(); now != began {
			a.tools.Ended(env, began)
		}
	}()
	c := r.subagent()
	if c == nil {
		// The subagents the turn delegates to share what started it and who asked, so a person's message joining it counts for them too
		origin := &turnOrigin{r: r}
		defer origin.end()
		ctx = context.WithValue(ctx, originKey{}, origin)
	} else {
		// A subagent's tools work for the session that delegated, whose surface and chat app they see. Nobody answers its questions or
		// prompts, its background news go to the parent as the settings allow, and guidance it is sent has a long tool hand its work to the
		// background
		env.Platform, env.Peer, env.Delegated, env.Clarify, env.Notify = c.platform, c.peer, c.delegated(), nil, c.notice
		c.asks(&asking)
	}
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
	// A preloaded skill may install a missing program, so the session's approvals ask you first
	ctx = packages.WithConsent(ctx, tools.ConsentOf(env))
	// The message is stored whatever becomes of the turn, so it can be sent again once what stopped it is fixed. The note of skills that
	// changed goes with it when the prompt could be built
	stored := false
	// The text the model is sent, with what the @ references the user wrote attached, and what each of them attached
	told, attachments := q.text, []*sessionsv1.Attachment(nil)
	// An append through a receipt stream leaves an end of the session and its last activity where they were, which the store's own append
	// moves. So a turn that writes through one takes the session up again before its first message, and keeps the time of its last
	// activity itself with the labels the session shows, on its own goroutine between its steps, where no other stamp of the run is
	// under way. A subagent's heartbeat keeps the time of its session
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
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not take up the ended session again for its turn")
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
			log.Debug().Str("session", id).Err(err).Msg("Could not record when the session was last active")
		}
	}
	defer func() {
		if stored {
			pulse(true)
		}
	}()
	// The user's message as the session keeps it, with what the model is sent of it
	row := func(note string) *sessionsv1.Message {
		message := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: cmp.Or(q.display, q.text), Media: q.media, PlatformId: q.platform,
			Attachments: attachments, Shown: q.chipped, DataUse: q.dataUse}
		if q.hidden {
			message.Display = "hidden"
		}
		// A notice is shown by its kind, under its title, and a heartbeat not at all (notices.go)
		if q.notice && q.kind != "" {
			message.Display, message.Shown = noticeDisplay(q.kind), q.title
		}
		if sent := strings.TrimSpace(told + "\n\n" + note); sent != message.Text {
			message.Sent = sent
		}
		// The message names the input the ledger admitted it as, so whoever sent the input can ask whether it was taken
		r.mu.Lock()
		if r.claimed != nil {
			message.Admission = r.claimed.admission
		}
		r.mu.Unlock()
		return message
	}
	// The text the model reads of a message, as the store keeps it, and that of the turn's message as it was stored
	said := func(m *sessionsv1.Message) string {
		return strings.TrimSpace(strings.ToValidUTF8(contexts.Text(m), "�"))
	}
	ownText := ""
	// Stores the user's message, whose row the turn's end names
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
	// A compaction during the turn stores the turn's message again under another row, or folds it into the message that carries its
	// summary. As the turn ends its row is read as the session holds it then: the copy, which the turn's result and the hosts address while
	// it is the message word for word, the live part of a summary carrier included, or the message that took it in, which a refusal takes
	// the turn out from while the hosts are given no row (upstream export_current_turn_boundary, refused_turn_boundary_row_id)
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
	// While a stop of icebath holds the profile no turn starts: the message is kept, for /retry once the stop is lifted
	if why := a.paused(r); why != "" {
		return errors.Join(keep(""), errors.New(why+" Your message is kept: send /retry once the stop is lifted."))
	}
	// A mixture of agents the message or the session goes through has its acting model run the turn, its advisers asked as it goes
	if _, err := a.bindMixture(ctx, r, settings, q); err != nil {
		return errors.Join(keep(""), err)
	}
	defer a.unbindMixture(r)
	instance, route, err := a.step(ctx, r)
	// A main route that can't be had before any request goes out moves the session onto its fallback chain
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
	// The prompt is built for the main model, a fallback taking its place named in it as each call goes
	primaryInstance, primary, err := a.routeBy(r, settings, a.requesting(ctx, r))
	if err != nil {
		primaryInstance, primary = instance, route
	}
	focus, coding := agentprompt.Focusing(settings, surface, env.Cwd)
	// The tools the turn's requests carry, tool search in place of those it finds while it is on
	assembly := a.assemble(ctx, r, env, settings, primary, a.offered(env, focus, c))
	// The tools this surface built, before the pin folds them onto those the session's requests carry: the surface note names the pinned
	// ones that are not among them
	surfaced := make([]string, 0, len(assembly.Defs))
	for _, def := range assembly.Defs {
		surfaced = append(surfaced, def.Name)
	}
	// The tools fold onto those the session's requests carry, so the bytes that head every request stay as sent
	a.restorePin(ctx, r, store, env, &assembly)
	definitions := assembly.Definitions
	byName := map[string]tools.Def{}
	th.offered = make([]string, 0, len(assembly.Defs))
	for _, def := range assembly.Defs {
		byName[def.Name] = def
		th.offered = append(th.offered, def.Name)
	}
	shape := shaping{surface: surface, focus: focus}
	// The prompt as the turn starts takes what telling the focus found of the session's folder, so the folder is looked at once. One built
	// again later in the turn looks at it again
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
		// The hooks of the turn's start call the session's helper models as the session does, such as memory making its search question
		block, extra, notices := a.preLLM(auxiliary.WithClient(ctx, env.Aux), r, settings, th, history, route.Model, q.text, q.dataUse)
		if block != "" {
			// A message a hook refused is kept withheld, and the turn ends with the hook's reason. A background result that a hook refused
			// is not offered again, because the hook would refuse it each time
			if err := save(a.keepWithheld(row(""))); err != nil {
				return err
			}
			th.exit = blockedExit
			return a.answer(ctx, store, r, settings, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: block})
		}
		// What the hooks have to tell, such as the memories recalled for the message, the user is shown as the turn starts
		for _, notice := range notices {
			a.tell(r, notice)
		}
		// What the hooks give the turn, the newest change of the profile's Bot Desktop, the notes kept for this reply such as reactions to
		// replies, what went live for the session that no tool result carried, what a language server found late in edits of an earlier
		// turn, the note of a session answered on another surface than the model was last told, its stored prompt kept whole, then the
		// skills that changed go with the message
		notes := append(append([]string{extra, r.screenNote(), a.takeNotes(r.sessionID()), r.takeLive()},
			a.tools.Notes(ctx, r.sessionID(), time.Time{})...), a.surfaceNote(r, built, history, penv, a.pinnedTools(r), surfaced), note)
		// The install's very first message a user writes goes with the note that has the agent say hello (firstrun.go), and files of the
		// folder a checkpoint put back since the last turn are told (restored.go)
		notes = append(notes, a.firstContact(ctx, store, r, q, session, history), a.restoredNote(r, settings, session))
		note = strings.Join(slices.DeleteFunc(notes, func(n string) bool { return strings.TrimSpace(n) == "" }), "\n\n")
	}
	// What the @ references the user wrote attach goes with the message. One whose references take more of the model's window than the
	// settings let a message take is kept as written and not sent
	if told, attachments, err = a.refer(ctx, r, settings, session, env, route, q); err != nil {
		return errors.Join(keep(note), err)
	}
	defer a.referSteers(ctx, r, settings, session, env, route)()
	// A user's message to a model whose tokenizer is not here asks before it downloads, its tokens estimated until then
	if c == nil && q.text != "" && !q.hidden && !q.notice && a.tokenizers != nil && env.Gate != nil {
		a.tokenizers.Offer(ctx, settings, route, r.sessionID(), func(ctx context.Context, key, what, about string) error {
			return env.Gate(ctx, tools.Gate{Key: key, Description: what, Target: about})
		})
	}
	if err := keep(note); err != nil {
		return err
	}
	// A subagent's session is titled from its goal with no model call. A person's message titles the session, but never a notice, a cron
	// session, which names itself, or a one-shot run, which nothing shows the title of
	if q.text != "" && !q.hidden && !q.notice {
		if c != nil {
			a.subagentTitle(ctx, r, store, q.text)
		} else if surface != "cron" && !r.oneshot {
			// A chat app's message is titled from the words its user typed alone, never from what the chat put above them for the model
			// (upstream title_user_message), and one they typed nothing in from what the transcript shows of it
			display, text := q.display, q.text
			if q.typed != "" {
				display, text = "", q.typed
			}
			message, preview := titleParts(display, text)
			a.title(ctx, r, store, env.Aux, route, message, preview)
		}
	}
	// A turn the user spoke runs on the voice mode model and effort, the session's own route put back however it ends
	if q.voice {
		a.speakTurn(ctx, r, settings, env.Aux, route, func(voice provider.Route) int {
			history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
			if err != nil {
				return 0
			}
			return requestTokens(a.priced(settings, voice), noted(built.messages(voice, primary), history), sent(history), definitions)
		})
		defer a.endVoice(r)
	}
	guard := newGuardrails(guardLimits(settings, surface), reachable(assembly))
	batch, single := toolLimits(settings)
	limit := settings.GetInt(agentconfig.MaxTurns)
	ratio := cast.ToFloat64(settings.Get(agentconfig.BudgetWarning))
	if ratio <= 0 {
		// A session whose work wants the notice, such as a board worker, has it at the share that work asks for while no setting says when
		ratio = a.tools.Warns(ctx, env)
	}
	budget := settings.GetDuration(agentconfig.RunBudget)
	started := time.Now()
	var deadline time.Time
	if budget > 0 {
		deadline = started.Add(budget)
	}
	// The first request of a turn the user started says so, the provider counting it as theirs. One that goes on toward a goal, or that
	// another hidden prompt of the session's own starts, is not
	personal := c == nil && !q.notice && !q.auto && !q.hidden
	if personal {
		turns := a.turns.Add(1)
		r.mu.Lock()
		r.userTurns = turns
		r.mu.Unlock()
	}
	// The same step started again since the model last answered is bounded by the retries a call may make
	restartLimit := settings.GetInt(agentconfig.APIMaxRetries)
	warned, wrapped := false, false
	// Times the turn went on to answer late language server verdicts, to check its edits, for the hooks that check them and while a
	// registrant held it open, and the answer it held back meanwhile
	verdicts, nudges, hooked, held := 0, 0, 0, 0
	// Replies sent back to work in a row for only promising work, or for ending it on a fragment
	promised := 0
	// Replies that came back with nothing in them, as the guard of their retries counts them, and those that said they called a tool but
	// carried no call (empty.go)
	var blank blanking
	// The model answered with a compaction handoff in this turn already and was asked again once
	echoRetried := false
	droppedCalls := 0
	interim := ""
	// The answer of the last step was held back for guidance that came while it was written
	awaiting := false
	r.mu.Lock()
	r.edited, r.unmade = nil, unmadeAnew()
	r.mu.Unlock()
	searching := a.searching(settings, byName)
	var strike vetted
	r.begin()
	// The window of automatic and first reply speed opens for a reply the user waits on, and closes for any other
	a.beginFast(ctx, r, settings, personal)
	a.sweep(settings)
	// How long the session lay idle before this turn, for the compaction of a session resumed after a pause
	idle := time.Duration(0)
	if updated := session.GetUpdated(); updated != nil {
		idle = time.Since(updated.AsTime())
	}
	fresh := true
	// A reply cut short is continued within the turn. What came of it is kept as the reply when the turn ends before it is whole
	var cont continuation
	// Replies the model left unfinished in this turn, whose next request asks through cont for more room and no reasoning
	unfin := unfinishing{cont: &cont}
	defer func() {
		// A stop during a model request closed the reply already (keepPartial), with every part of it that was shown
		if err == nil || len(cont.parts) == 0 || th.calling {
			return
		}
		if text := strings.TrimSpace(transport.StripReasoning(cont.absorb(""))); text != "" {
			// The part kept is the model's text, which the session keeps masked as it keeps any reply. A held turn showed none of it, so it
			// reaches the windows only as the transform_llm_output hooks rewrote it, a stopped turn's too (upstream settle_held_final)
			partial := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: terminal.RedactReply(settings, text), FinishReason: "length"}
			if th.held {
				a.transformHeld(context.WithoutCancel(ctx), settings, th, partial)
			}
			if kept := a.append(store, r, partial); kept != nil {
				log.Warn().Str("session", r.sessionID()).Err(kept).
					Msg("Could not keep the part of the reply that came before the turn failed")
			}
		}
	}()
	// A turn that stored no message of its own anchors the history Canonical cleans at the newest row from before it, read before any step
	// writes a row
	if !own {
		before, err := store.Messages(ctx, r.sessionID(), sessions.Model)
		if err != nil {
			return err
		}
		if len(before) > 0 {
			anchor = before[len(before)-1].GetUid()
		}
	}
	for step := 0; ; step++ {
		// A stop that came between two steps, such as while a correction started the step again, ends the turn here and asks nothing more,
		// as a stop at the top of upstream's loop does: an answer held for guidance stands as the reply, and what showed of a request a
		// correction stopped stays as an interrupted reply. A reply being continued is kept by the turn's end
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
		// A chat app is told how far the turn got against its limit as it goes
		r.mu.Lock()
		r.step, r.steps = step+1, limit
		r.mu.Unlock()
		if limit > 0 && step >= limit {
			if awaiting {
				// The answer the guidance came during stands as the reply, and the guidance is the next message
				return a.standHeld(ctx, store, r, settings, th, interim)
			}
			if c != nil {
				c.mu.Lock()
				c.exit = "max_iterations"
				c.mu.Unlock()
			}
			if interim != "" {
				// The answer held back while the turn checked its work stands as the reply of a turn that used up its steps without a final
				// answer of its own (upstream _resolve_budget_fallback)
				th.exit = fmt.Sprintf("%s(%d/%d)", agentfailure.ExitSteps, min(step, limit), limit)
				return a.standHeld(ctx, store, r, settings, th, interim)
			}
			return a.summarize(ctx, r, store, settings, env, session, built, definitions, limit, searching, deadline, anchor, own, started)
		}
		// Guidance that came since the last step is read at this one, after the reply it came during is whole. Guidance at the step limit
		// is the next message instead, which the summary asked for could not act on
		if len(cont.parts) == 0 {
			// A correction that stopped the last request is read first, what showed of that request kept before it (redirect.go)
			redirected, err := a.redirected(store, r)
			if err != nil {
				return err
			}
			delivered, err := a.steered(store, r)
			if err != nil {
				return err
			}
			// An answer held for guidance the user took back before it was read stands as the reply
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
		// Every part of the step takes the route resolved here once, under the turn's context
		instance, route, err := a.step(ctx, r)
		// A main route that can't be had before any request goes out moves the session onto its fallback chain
		if err != nil && a.unroutable(ctx, r, settings, err) {
			instance, route, err = a.step(ctx, r)
		}
		if err != nil {
			return err
		}
		bind(route)
		th.model, th.provider = route.Model, route.Provider
		// The record says the route the step really runs on, and why where it is not the session's own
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
		// The history from before the turn is replayed as every request and resume replays it, the turn's own rows as written. The images of
		// the oldest tool results leave a request that would carry more of them than a provider takes in one
		messages := a.evictImages(r, r.outgoing(sent(env.Aux.Shown(ctx, a.replaying(history, anchor, own, started),
			settings.GetInt(agentconfig.ReplayImages)))))
		if engine != nil {
			messages = selected(r, engine, messages, history, cenv.Window)
		}
		// A chat of a chat app that could not be shortened is sent its newest messages alone (tidy.go)
		messages = a.bounded(settings, surface, messages)
		// On a route that has not answered this prefix yet the stored messages are pruned first, and a step that stored a prune is taken
		// again from the pruned transcript
		if offloaded := a.routeOffload(ctx, r, settings, cenv, engine, messages); !slices.Equal(offloaded, messages) {
			step--
			continue
		}
		head := noted(built.messages(route, primary), history)
		a.restoreAnchor(ctx, r, history)
		stored, anchored := r.pressure(history, head, messages, definitions)
		// What the request carries beyond the stored messages weighs too: the reply being continued with its nudges, and the hint of a retry
		// after an empty reply (upstream assemble_api_request)
		beyond := 0
		if extra := slices.Clone(cont.tail); len(extra) > 0 || blank.hint != "" {
			if blank.hint != "" {
				extra = append(extra, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: blank.hint})
			}
			beyond = r.pricing().estimate(extra)
		}
		tokens := stored + beyond
		// A route whose provider keeps the conversation compacts it on its own side, and an automatic compression its size calls for is
		// recorded as left to the provider
		if engine == nil && a.transports.Holds(route) {
			trigger := "pre_api"
			if step == 0 {
				trigger = "preflight"
			}
			a.logLeft(ctx, r, settings, route, cenv.Window, tokens, trigger)
		}
		// A rough estimate over the trigger would wait for the provider's count of the next request: it is had now where the provider counts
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
				return r.weigh(noted(built.messages(route, primary), current), sent(current), definitions)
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
				// The smaller request a compaction made gets retries and reminders of its own
				blank.compacted()
				step--
				continue
			}
		}
		a.settle(r, settings)
		guide := a.counsel(ctx, r, settings, env.Aux, history)
		// Guidance is read at the start of a step, so a wait for a failing provider takes it only while no cut reply is being continued
		response, route, err := a.outlast(ctx, r, settings, instance, route, deadline, len(cont.parts) == 0, func(instance provider.Instance,
			route provider.Route) *provider.Request {
			// A fallback model that took over after a safety refusal answers anew, rather than going on with the reply being continued
			if r.recovery.refiled {
				r.recovery.refiled = false
				cont = continuation{}
			}
			// The images converted to those the attempt's route takes, the hint of a retry after what the model reads last, then every
			// empty message filled, last
			outgoing := append(append(append(noted(built.messages(route, primary), history), messages...), guide...), cont.tail...)
			outgoing = a.healRequest(r, settings, tailed(a.routeImages(r, instance.Spec, outgoing), blank.hint))
			request := &provider.Request{
				Model:              route.Model,
				Messages:           outgoing,
				Tools:              definitions,
				Temperature:        r.actingTemperature(),
				MaxTokens:          r.recovery.takeAfford(cont.cap(r.outputCap(instance.Spec.DefaultMaxTokens))),
				Reasoning:          provider.ReasoningRequest{Effort: a.reasoningOf(ctx, settings, route, cont.effort(a.effort(r)))},
				SessionID:          r.sessionID(),
				CacheScope:         a.cacheScope(ctx, r),
				StaticSystemPrefix: built.static,
				WebSearch:          searching,
				Extra:              a.requestFields(r, settings, route, engine),
				Config:             settings,
				Deadline:           deadline,
				UserTurn:           personal,
				Source:             surfaceOf(session),
				// The prompt the session keeps for a route whose runtime keeps it, the cache lifetime the session asks for, and each attempt
				// kept warm while its reply generates
				SessionSystem: built.session(route, primary),
				CacheTier:     a.cacheTier(r),
				Sending:       a.sending(r, route),
				Session:       a.hosting(r, env, store),
				// A retry of a reply that came back with nothing is answered from no response cache, which would give the same nothing
				Fresh: blank.streak.Retries() > 0,
				// The limits on data use that what the request carries asks, with those of everything the session holds
				DataUse: contexts.DataUse(slices.Concat(history, outgoing)),
			}
			// The first request the user's turn builds is theirs, never a retry of it or a fallback model's build of it
			personal = false
			// A side question asks over the request as it went, so the provider's prompt cache holds for it
			r.keepSent(request, route)
			return request
		})
		// A correction of the person stopped the request or crossed its answer, which is discarded: the step is taken again with it. Past
		// the restarts the retries allow the turn ends, and the correction it did not read is the next message (unsteered)
		if errors.Is(err, errRedirected) {
			if !th.restarts.again(restartLimit) {
				th.exit = agentfailure.ExitRedirects
				// No step keeps what showed of the stopped request, so it leaves the windows, and a late piece of it is fenced out
				r.writer.Add(1)
				r.hold.reset()
				r.restart()
				log.Warn().Str("session", r.sessionID()).Int("limit", restartLimit).
					Msg("The turn started its step again for corrections more times than its retries allow, so it ends")
				return nil
			}
			step--
			continue
		}
		// Guidance that came while the turn waited for a failing provider is read as the step is taken again. Past the restarts the
		// retries allow the turn ends, and the guidance it did not read is the next message
		if errors.Is(err, errSteered) {
			if !th.restarts.again(restartLimit) {
				th.exit = agentfailure.ExitRedirects
				log.Warn().Str("session", r.sessionID()).Int("limit", restartLimit).
					Msg("The turn started its step again for guidance more times than its retries allow, so it ends")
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
		// The hint of a retry went with the request that answered, and the next request goes without it
		blank.hint = ""
		// The replayed items the provider refused leave the stored replies, so no later request sends them again, also after a restart
		a.dropCarried(ctx, store, r, route, response.Dropped)
		// A reply that says the provider compacted the conversation it keeps, or carries a checkpoint of that compaction, is a compaction
		// the provider ran, which the hooks hear of as one the agent only saw, with the summaries the session took so far
		if response.Compacted || a.checkpointed(response.Message) {
			count := -1
			if engine != nil {
				count = engine.Status().Compressions
			}
			a.publish(ctx, r, settings, hooks.NativeRecord(r.sessionID(), count), r.sessionID())
		}
		a.observe(r, engine, response.Usage, history)
		// A window found by stepping down is saved once a reply came back under it
		a.confirmWindow(r, route)
		c.answered()
		reply := response.Message
		// The output cap the answered request carried, which the credit the account has left may have lowered
		asked := cont.cap(r.outputCap(instance.Spec.DefaultMaxTokens))
		r.mu.Lock()
		if r.sent != nil && r.sent.request != nil && r.sent.request.MaxTokens > 0 {
			asked = r.sent.request.MaxTokens
		}
		r.mu.Unlock()
		// A reply its provider said it stopped that was really cut at its output limit is continued as a cut one
		if a.cutAsStop(ctx, settings, route, response, asked, history) {
			response.FinishReason = "length"
		}
		th.finish, th.model, th.provider = response.FinishReason, route.Model, route.Provider
		cont.boost = 0
		if response.FinishReason == "length" {
			// The part that came is shown as it streamed, what the hold kept back of it included
			a.settleHold(r, true)
			again, err := a.truncated(ctx, store, r, settings, &cont, route, response, env.Window, asked)
			if again {
				// A continuation is the same reply going on, so it takes no step of its own
				step--
				continue
			}
			return err
		}
		// The model answered, so the restarts of the step count from here. A reply cut at its length goes on as the same reply, and one its
		// safety filter refused is no answer (upstream apply_retry_restarts)
		if response.FinishReason != "content_filter" {
			th.restarts.answered()
		}
		// What came of a reply cut short leads the part that finished it
		if len(cont.parts) > 0 {
			reply.Text = cont.absorb(reply.GetText())
		}
		// The session keeps the reply, and every later request sends it back, with the values held for the profile masked, its secrets
		// where the profile hides them and phone numbers unless it shows them, before anything weighs, stores or shows it
		reply.Text = terminal.RedactReply(settings, reply.GetText())
		reply.Reasoning = terminal.RedactReply(settings, reply.GetReasoning())
		// The reasoning tokens the provider counted for the reply, which price its reasoning when a later request replays it
		reply.ReasoningTokens = 0
		if usage := response.Usage; usage != nil && usage.Reasoning > 0 {
			reply.ReasoningTokens = usage.Reasoning
		}
		cont.tail, cont.calls, cont.nudges, cont.noThinking = nil, 0, 0, false
		if response.FinishReason == "content_filter" {
			// A safety filter judges the whole conversation the same way each time, so the reply is not asked for again: a fallback model
			// answers in its place, and without one the turn ends refused with what the provider said of the refusal, which it does not store
			declined := strings.TrimSpace(response.Declined)
			refusal := &provider.APIError{Provider: route.Provider, Model: route.Model, Kind: provider.ErrContentFilter,
				Message: cmp.Or(strings.TrimSpace(reply.GetText()), strings.TrimSpace(reply.GetReasoning()), declined)}
			log.Warn().Str("session", r.sessionID()).Str("model", route.Model).Str("provider", route.Provider).Str("finish", response.FinishReason).
				Str("declined", strs.Head(declined, 500)).Msgf("The provider's safety filter refused the reply: %s", strs.Head(refusal.Message, 500))
			if a.fallbackLeft(r, settings) {
				a.tell(r, "⚠ The provider's safety filter refused the reply, so a fallback model takes over.")
				if a.failover(ctx, r, settings, route, refusal, safetyReason) {
					r.recovery.refiled = true
					r.restart()
					// The step starts again on the fallback model only so often since the model last answered, then the turn ends refused
					if !th.restarts.again(restartLimit) {
						th.exit = agentfailure.ExitRebuilt
						log.Warn().Str("session", r.sessionID()).Int("limit", restartLimit).
							Msg("The turn started its step again on a fallback model more times than its retries allow, so it ends")
						return refusal
					}
					step--
					continue
				}
			}
			return refusal
		}
		if len(reply.GetToolCalls()) > 0 {
			// The reply is shown as it streamed, what the hold kept back of it included
			a.settleHold(r, true)
			// A tool_call of several tools becomes one call per tool, then repeated calls and delegations past the limit leave. The blocks
			// the provider's record of the reply keeps for its calls follow, so the record replays only the calls the session keeps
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
			// A bare bracketed marker beside a call, such as [memory], is scaffolding the model would read again with every later request
			if bareMarker.MatchString(strings.TrimSpace(reply.GetText())) {
				log.Warn().Str("session", r.sessionID()).Msgf("Discarding bare tool-call marker from assistant content: %s", reply.GetText())
				reply.Text = ""
			}
			// The ids the provider's record knows the calls by, before the check makes them unique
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
				// None of the calls is kept, so the provider's record keeps none of their blocks
				a.transports.Rewrite(reply, known, nil)
				reply.ToolCalls = nil
				if reply.GetText() != "" || reply.GetReasoning() != "" {
					// A held turn shows none of its words the hooks did not see first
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
		// A reply its model left unfinished, such as one of reasoning or commentary alone with no answer and no call, is asked to go on a few
		// times before it stands as it is. What streamed of it is shown with what the hold kept back
		if len(reply.GetToolCalls()) == 0 && response.FinishReason == "incomplete" {
			a.settleHold(r, true)
		}
		switch next, err := a.unfinished(ctx, store, r, settings, th, &unfin, route, response, reply, history); {
		case err != nil:
			return err
		case next == unfinishedAgain:
			continue
		case next == unfinishedSwitched:
			// The fallback model is asked once more even when the stalled reply took the last step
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
			// A reply that repeats a compaction handoff is never shown: the first is asked again with a hint on the request's tail, and a
			// second counts as a reply with nothing in it
			if echoed(reply.GetText()) {
				a.settleHold(r, false)
				if !echoRetried {
					echoRetried = true
					log.Warn().Str("session", r.sessionID()).Msgf("Model answered with the compaction handoff (%d chars), asking it to reply",
						len(reply.GetText()))
					a.tell(r, "The model repeated its compaction summary in place of an answer, so it is asked to answer.")
					blank.hint = echoRetryHint
					r.restart()
					continue
				}
				log.Warn().Str("session", r.sessionID()).Msg("Model repeated the compaction handoff again, treating the reply as empty")
				reply.Text = ""
			} else {
				a.settleHold(r, true)
			}
			// Guidance that came while the model answered is read before the answer stands: the answer is kept as interim and the turn
			// goes on to its next step, where the guidance is read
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
			// A reply with nothing in it is helped to something, asked again, handed to a fallback model or ends the reply, before anything
			// else weighs it
			switch got, err := a.blank(ctx, store, r, settings, th, &blank, route, response, reply, history); {
			case err != nil:
				return err
			case got == blankAgain:
				continue
			case got == blankSwitched:
				// The fallback hop is a provider switch, not a model turn: it takes no step
				step--
				continue
			case got == blankDone && engine != nil:
				return a.finished(ctx, r, settings, cenv, engine)
			case got == blankDone:
				return nil
			}
			// A reply that only says what the model will do, or that ends the work on a fragment, is sent back to work before it stands
			if again, err := a.sendBack(ctx, store, r, settings, th, route, reply, q.text, history, len(definitions) > 0, &promised); err != nil {
				return err
			} else if again {
				continue
			}
			// A reply that said it called a tool but carries no call is asked for the call, three times at most
			if again, err := a.dropped(store, r, route, response, reply, &droppedCalls); err != nil {
				return err
			} else if again {
				continue
			}
			if gate, reason := a.stopGate(ctx, r, env, settings, reply.GetText(), &verdicts, &nudges, &hooked, &held); gate != "" {
				reply.FinishReason = reason
				if th.held {
					// A held turn shows no answer the hooks did not rewrite, the one it holds back meanwhile included
					a.transformHeld(ctx, settings, th, reply)
				}
				if err := a.append(store, r, reply); err != nil {
					return err
				}
				// The nudge lives within its turn, and the model is not sent it once a later turn started
				if err := a.append(store, r, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: gate, Display: "hidden",
					Category: scaffoldRow}); err != nil {
					return err
				}
				interim = cmp.Or(strings.TrimSpace(reply.GetText()), interim)
				continue
			}
			// A reply blank helped to something ends the turn for its reason, and one that repeats text the windows were shown says so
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
		// A call landed: the reminders to go on from reasoning start over with the retries they spent, the nudge after tool results may
		// come again for a later round, and the count of replies that announced a call without one starts over
		blank.landed()
		droppedCalls = 0
		// The words the unfinished reply before said already were told to the stream observers, so they are not told again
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
			// A compaction the session nears is prepared while the tools run, over the history through the reply that called them
			current, err := store.Messages(ctx, r.sessionID(), sessions.Model)
			if err != nil {
				return err
			}
			engine.Prepare(a.ctx, cenv, current, "tool-batch")
		}
		// A reply whose calls all go to tools that take no step, such as code that calls other tools itself, gives the turn its step back
		stepless := a.stepless(reply.GetToolCalls(), byName)
		// The step that reads the batch's results, as the step budget stands when it starts (upstream counts the call it is about to make)
		next := step + 2
		if stepless {
			next--
		}
		x := &executor{a: a, r: r, env: env, tools: byName, guard: guard, batch: batch, single: single, tally: &th.tally, asking: asking,
			commit: func(message *sessionsv1.Message) error { return a.append(store, r, message) },
			tail: func() string {
				// The notes of what went live while the batch ran go first, each delivered once, then what a language server found in the
				// edits of the batch after their results returned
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
				// Results a stop cut short urge no more work, and a step past the limit is never taken
				if ctx.Err() == nil && ratio > 0 && ratio <= 1 && limit > 1 && !warned && next <= limit &&
					float64(next) >= math.Min(ratio*float64(limit), float64(limit-1)) {
					warned = true
					notes = append(notes, fmt.Sprintf(budgetWarning, next, limit)+a.tools.Remind(ctx, env, next, limit))
				}
				return strings.Join(notes, "\n\n")
			}}
		// Each project the calls change is snapshotted again before this reply's calls change it
		a.tools.Stepped(r.sessionID())
		// The calls name the model request that made them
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
			// The turn's result keeps the guardrails' verdict that stopped it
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
			pressure, _ := r.pressure(current, noted(built.messages(route, primary), current), sent(current), definitions)
			if reply, err := a.postTool(ctx, r, settings, cenv, engine, pressure); err != nil {
				return err
			} else if reply != "" {
				return a.ending(r, reply)
			}
		}
		// The turn goes on past the round's results, which counts as progress and is what a subagent shows it doing
		r.touch(fmt.Sprintf("tool results posted, continuing iteration #%d", th.calls))
	}
}

// Why a session moves to its next fallback model when the provider's safety filter refused its request
const safetyReason = "the provider's safety filter refused the request"

// Structural name and English of the notice shown with a message whose turn the provider's safety filter refused. A catalog of the
// session's language, or a language pack, says the notice in that language under the name
const (
	refusedNoticeName = "notice:content_refused:text"
	refusedNotice     = "The provider's safety filter refused this message, so the model no longer sees it. Try a different request."
)

// Whether the turn ended because the provider's safety filter refused it
func safetyRefusal(err error) bool {
	failure, ok := errors.AsType[*provider.APIError](err)
	return ok && failure.Kind == provider.ErrContentFilter
}

// Whether a request that failed moves the session to its next fallback model because the provider's safety filter refused it: the plugin
// that classified the failure, if one did, left that to the kind
func safetyFallback(err error) bool {
	failure, ok := errors.AsType[*provider.APIError](err)
	return ok && failure.Kind == provider.ErrContentFilter && failure.Fallback == nil
}

// Takes the turn that the provider's safety filter refused out of what the model reads, from the row that started it on, so the filter is not
// handed the same conversation again with the next message and the session is not stuck. The message the user sent stays shown, with the
// notice of the refusal in the language of the session, and the watchers of the session are told what is shown now. It gives the turn's
// failure with a line that says the message left the conversation, or the failure as it was when nothing was taken out
func (a *Agent) retainRefused(ctx context.Context, store sessions.Store, r *run, boundary int64, failure error, notice,
	told string) error {
	id := r.sessionID()
	r.writing.Lock()
	defer r.writing.Unlock()
	// What the windows show before the retention, against which they are told what changed. A transcript that can't be read is shown to
	// them whole again
	before, err := store.Messages(a.ctx, id, sessions.Display)
	unread := err != nil
	if unread {
		log.Debug().Str("session", id).Err(err).Msg("Could not read what the session showed before its refused turn was taken out")
	}
	retained, err := store.RetainRefused(a.ctx, id, boundary, notice)
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Could not take the refused turn out of the session")
		return failure
	}
	if !retained {
		return failure
	}
	failure = fmt.Errorf("%w\n%s", failure, told)
	after, err := store.Messages(a.ctx, id, sessions.Display)
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Could not read the session after its refused turn was taken out")
		return failure
	}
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
	// The notices told during the turn, and the failure told after it, follow the last message shown
	last := int64(0)
	if n := len(after); n > 0 {
		last = after[n-1].GetId()
	}
	r.forget(last)
	return failure
}

// standHeld makes the answer the turn held back the reply it ends with. The transform_llm_output hooks rewrite it where the turn is not
// held (a held turn's was rewritten as it was kept), the settlement of the turn's claim keeps whether they did, and the footer of the files
// the turn changed follows it. The session's last row before the nudges that sent it back to work takes the rewrite in its place. A session
// that ends elsewhere, such as on the results of calls the model made after it, is closed with the answer, so a reply the user is given
// always has its row (upstream _persist_step, _store_rewrite_on_tail, _close_transcript_tail)
func (a *Agent) standHeld(ctx context.Context, store sessions.Store, r *run, settings *config.Config, th *turning, interim string) error {
	if interim == "" {
		return nil
	}
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		return err
	}
	// The nudges that sent the answer back to work leave what a later turn is sent, so the row before them is the session's last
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
		// The model is sent its own words, as with any reply the hooks rewrote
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
	// The row keeps the answer as the windows showed it, and the reply the turn ends with names the files it changed
	a.footed(ctx, r, settings, answer)
	return nil
}

// The model's last word at the step limit: asked to sum up what it did without calling more tools, its answer stored as the turn's reply.
// It is asked as each step of the turn asks: over the messages as a step sends them, with the fields, the output room and the session a
// step's request carries
func (a *Agent) summarize(ctx context.Context, r *run, store sessions.Store, settings *config.Config, env *tools.Env, session *sessionsv1.Session,
	built *system, definitions []map[string]any, limit int, searching string, deadline time.Time, anchor string, own bool,
	started time.Time) error {
	// The one line where the reply stopped. The count is the limit in force for the run, a subagent's own in a subagent
	a.tell(r, fmt.Sprintf("The reply stopped at its limit of %s. Send a message to continue.", strs.Count(limit, "step")))
	if th := turningOf(ctx); th != nil {
		// The steps the turn took count against the limit, the summary asked for here never (logExit)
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
	// A main route that can't be had before any request goes out moves the session onto its fallback chain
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
	// The images the replay keeps and the provider takes, the messages the context engine picks, a chat app's newest alone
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
			// The responses and messages wires are asked with no tools at all, as the request says. Chat completions keeps the turn's
			offer := definitions
			if route.Mode == provider.ModeCodexResponses || route.Mode == provider.ModeAnthropicMessages {
				offer = nil
			}
			outgoing := a.healRequest(r, settings, a.routeImages(r, instance.Spec, append(noted(built.messages(route, primary), history), messages...)))
			return &provider.Request{Model: route.Model, Messages: outgoing, Tools: offer,
				Temperature: r.actingTemperature(), MaxTokens: r.recovery.takeAfford(r.outputCap(instance.Spec.DefaultMaxTokens)),
				Reasoning: provider.ReasoningRequest{Effort: a.reasoningOf(ctx, settings, route, a.effort(r))}, SessionID: r.sessionID(), CacheScope: a.cacheScope(ctx, r),
				StaticSystemPrefix: built.static, WebSearch: searching, Extra: a.requestFields(r, settings, route, engine), Config: settings,
				Deadline: deadline, Source: surfaceOf(session), SessionSystem: built.session(route, primary), CacheTier: a.cacheTier(r),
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
	// A summary the model could not give keeps the history whole for the model, and shows nothing past the line before
	reply := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: terminal.RedactReply(settings, text)}
	if text == "" {
		reply.Text, reply.Display = agentfailure.Site(agentfailure.NoSummary, agentfailure.Fields{Limit: limit}), "hidden"
	}
	return a.answer(ctx, store, r, settings, reply)
}

// History a request replays: the rows from before the turn cleaned by contexts.Canonical at the turn's start, the turn's own rows as written.
// The split is by the anchor's uid, which a compaction's copy of the row keeps: the turn's own message, left out of the cleaned rows (own),
// or the newest row from before a turn that stored none. With the anchor gone nothing is cleaned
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

// Whether the reply carries a checkpoint of the provider's own compaction, in a carrier of the wire that answered it
func (a *Agent) checkpointed(reply *sessionsv1.Message) bool {
	for key, carrier := range reply.GetCarriers() {
		if a.transports.Shedder(key, carrier) != nil {
			return true
		}
	}
	return false
}

// Messages as the model is sent them: a message's text in place of what it shows when the two differ, and without what the user typed of
// a message a pre_llm_call hook withheld. A nudge that lives within its turn is left out once a later turn started
func sent(messages []*sessionsv1.Message) []*sessionsv1.Message {
	// The newest message of the user that is neither such a nudge nor guidance given while a turn ran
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

// Whether every call of a reply that ran goes to a tool that takes no step, a tool_call of one tool judged by that tool. A call of a tool the
// turn does not offer ran nothing and is not weighed. false for a reply none of whose calls ran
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

// Whether the words the windows show of a reply are those of the unfinished reply the session stored last, which the stream observers
// were told already
func repeatsUnfinished(history []*sessionsv1.Message, reply *sessionsv1.Message) bool {
	if len(history) == 0 {
		return false
	}
	last, seen := history[len(history)-1], unfinishedText(reply)
	return seen != "" && last.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && last.GetFinishReason() == "incomplete" && unfinishedText(last) == seen
}

// Text the model was sent of a message, what it shows when it was sent that
func sentText(m *sessionsv1.Message) string {
	return cmp.Or(m.GetSent(), m.GetText())
}

// Tools of the turn: every tool offered to the session, those that have nothing to do with code left out in the coding focus posture, and
// for a subagent those no subagent is offered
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

// Calls of a reply with those of delegate_task past the subagents one call may start dropped, the others kept in their order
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

// What keeps the turn going when the model answers without calls, empty to end it, and the finish reason of the answer it holds back: a
// registrant holding the turn open until the session did what its work owes, such as a board worker that must hand its task back; else the
// problems a language server found late in the turn's edits, waited for a few seconds, three times at most; else, the turn having changed
// code with no fresh passing check of it, the nudge to check it first, twice at most. Otherwise a hook's own reason to send the agent back,
// as often as the tools allow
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
	// A turn that changed nothing, and an answer that asks the user something, are never sent back to check: the user answers first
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

// Whether an answer ends asking the user something: its last line, past any closing marks, ends on a question mark
func asksPerson(final string) bool {
	lines := strings.Split(strings.TrimSpace(transport.StripReasoning(final)), "\n")
	last := strings.TrimRight(strings.TrimSpace(lines[len(lines)-1]), "*_`\"')]” ")
	return strings.HasSuffix(last, "?") || strings.HasSuffix(last, "？")
}

// Backend the turn's web_search tool searches with, for a provider whose own search can stand in for it. None when the turn offers no
// web_search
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

// Surface the session is shown on, whose hints its prompt carries: the one that has it now, otherwise where it was started, the terminal UI
// when nothing says
func platformOf(session *sessionsv1.Session) string {
	return cmp.Or(surfaceOf(session), "tui")
}

// Note for the turn about the skills that changed since the session's prompt was built, when the model was not told yet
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

// Whether a window that can answer prompts watches the session now
func (r *run) viewed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.life.clients) > 0
}

// What started a turn of a session's own agent and the person who asked, which the subagents it delegates to share as upstream shares the
// turn's event: a person's message joining the turn clears what started it for them too, and once the turn ended they keep it as it was
type turnOrigin struct {
	// Run of the session's own agent the turn is of, whose mu guards the rest
	r       *run
	started string
	asker   approvals.Asker
	ended   bool
}

type originKey struct{}

// What started the turn and who asked, as the turn has them now or had them as it ended. Nothing for no origin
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

// Keeps what started the turn and who asked as the turn ends, before its run takes the next turn
func (o *turnOrigin) end() {
	o.r.mu.Lock()
	defer o.r.mu.Unlock()
	o.started, o.asker, o.ended = o.r.started, o.r.asker, true
}

// Origin a subagent the run delegates to shares: the one of the subagent the run is, else the one of the turn the delegation is made in,
// else what started the run's turn and who asked as they stand now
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

// writesThrough returns the receipt stream the run writes its session through now. It is nil while the run writes with the store's own
// verbs: no turn of the run holds a stream, or the run moved onto a session the execution of its stream is not assigned to
func (r *run) writesThrough() *workers.Stream {
	stream := r.receipts()
	if stream == nil || stream.At().Session != r.sessionID() {
		return nil
	}
	return stream
}

// writesThroughOn returns the receipt stream the run writes its session through now while that session is the one given, nil otherwise:
// a write through the stream lands in the session the stream writes, whatever session the caller names
func (r *run) writesThroughOn(session string) *workers.Stream {
	if session != r.sessionID() {
		return nil
	}
	return r.writesThrough()
}

// receipted runs one write of a turn on its receipt stream. A write refused because a restore of the store began a new epoch for this
// process moves the execution to that epoch, where the stream sends the pending write again. When the pending write was this one, it
// landed without its answer, which blind reports, and the caller reads what it stored. When an earlier write was pending, this one goes
// again after it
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

// persist stores the message at the end of the session. While the run writes through a receipt stream, the message is the next write of
// that stream, under the turn lease the turn holds, so a write of a turn that is over is refused. The message takes the row state the
// store gave it, as the store's own append leaves it. Without a stream the store's own append stores it
func (a *Agent) persist(store sessions.Store, r *run, message *sessionsv1.Message) error {
	id := r.sessionID()
	stream := r.writesThrough()
	if stream == nil {
		return store.Append(a.ctx, id, message)
	}
	// The row carries its uid from here, so a write that landed without its answer is found again by it
	minted := message.GetUid() == ""
	if minted {
		message.Uid = strs.Random(16)
	}
	// Every message is stored as new, as the store's own append stores it, so the row sent names no stored row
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
	// Each text of the row is stored as UTF-8, the reasoning of every role kept as the store's own append keeps it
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
		log.Warn().Str("session", id).Err(err).Msg("Could not read the row of a message the session stored")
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

// annotate gives the message the row state a transcript write answered for it: its id, the time and version of its row, its uid, the
// uid of each of its tool calls in call order, and the uid of the call a tool result answers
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
