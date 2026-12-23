package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsserver "github.com/lotekrelay/icebath/v2/internal/sessions/server"
	surfaces "github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Notes a reply interrupted when icebath stopped resumes with, as its user row. They say the stop already happened, so a restart command
// in the history is not run again. They also say the interrupted task goes on to the latest unanswered request, and that a tool call with
// no recorded result has an unknown effect. resumedNote is for a reply a person can answer, resumedAlone for one nobody answers.
const (
	resumedHead = "[System note: Your previous turn was interrupted mid-run when icebath stopped. Any command in the history that " +
		"restarts or stops icebath has already run. Do not run it again and do not check that it ran. "
	resumedTools = "Do not run again a tool call whose result is in the history: resume from the first step that has no recorded " +
		"result. A tool call with no recorded result has an unknown effect, so look at the current state before trying it again. If the " +
		"effect cannot be checked and trying again could repeat something external or irreversible, "
	resumedNote = resumedHead + "Go through the history and continue the interrupted task until the latest request that has no answer " +
		"is done. You may say briefly that the session was restored, but do not stop there and do not ask what to do next. " +
		resumedTools + "stop and ask the person one specific question about that step.]"
	resumedAlone = resumedHead + "Nobody is here to answer, so do not announce that the session was restored and ask nothing. " +
		"Continue the interrupted task until it is done. " + resumedTools + "do not try it again and report that step as unverified.]"
)

// resumeNote returns the note r's interrupted reply resumes with: resumedAlone when nobody can answer it (a surface nobody answers on, a
// one-shot run, or a turn its client sent unattended), else resumedNote.
func resumeNote(r *run, flags turnFlags) string {
	r.mu.Lock()
	surface, oneshot := r.surface, r.oneshot
	r.mu.Unlock()
	if oneshot || flags.unattended || surfaces.IsAnswerless(surface) {
		return resumedAlone
	}
	return resumedNote
}

// ledger serializes store writes for a run (such as admissions and notices) outside the run's locks.
type ledger struct {
	mu      sync.Mutex
	pending []func(ctx context.Context, store sessions.Store)
	running bool
	// Closed when all writes queued so far complete (nil when no caller is waiting).
	quiet chan struct{}
	// Maps each input key to its admission ledger row ID or admission error, guarded by mu.
	rows    map[string]string
	refused map[string]error
}

// settled blocks until all writes currently queued in the ledger complete.
func (l *ledger) settled(ctx context.Context) error {
	l.mu.Lock()
	if !l.running {
		l.mu.Unlock()
		return nil
	}
	if l.quiet == nil {
		l.quiet = make(chan struct{})
	}
	quiet := l.quiet
	l.mu.Unlock()
	select {
	case <-quiet:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// kept records the admission ledger outcome for key (either the row ID or error), replacing any prior entry.
func (l *ledger) kept(key, row string, failure error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if failure != nil {
		if l.refused == nil {
			l.refused = map[string]error{}
		}
		l.refused[key] = failure
		delete(l.rows, key)
		return
	}
	if l.rows == nil {
		l.rows = map[string]string{}
	}
	l.rows[key] = row
	delete(l.refused, key)
}

// known returns the admission ledger row ID or error recorded for key, or empty and nil if not recorded.
func (l *ledger) known(key string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rows[key], l.refused[key]
}

// forget removes key from the ledger's in-memory admission tracking.
func (l *ledger) forget(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.rows, key)
	delete(l.refused, key)
}

// writeAdmission queues a store write on the run's admission ledger.
func (a *Agent) writeAdmission(r *run, write func(ctx context.Context, store sessions.Store)) {
	a.writeIn(r, &r.ledger, write)
}

// writeIn queues write to run sequentially outside in-memory locks. During Close it runs synchronously if unheld or drops writes after drain.
// A write of r's session that panics fails alone, and the writes queued behind it still run (crash.go).
func (a *Agent) writeIn(r *run, l *ledger, write func(ctx context.Context, store sessions.Store)) {
	l.mu.Lock()
	l.pending = append(l.pending, write)
	start := !l.running
	l.running = true
	l.mu.Unlock()
	if !start {
		return
	}
	// Clear remaining writes on drop or finish the active batch and wake any waiters.
	settle := func(drop bool) bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		if drop {
			l.pending = nil
		}
		if len(l.pending) > 0 {
			return false
		}
		l.running = false
		if l.quiet != nil {
			close(l.quiet)
			l.quiet = nil
		}
		return true
	}
	drain := func() {
		for !settle(false) {
			l.mu.Lock()
			next := l.pending[0]
			l.pending = l.pending[1:]
			l.mu.Unlock()
			if store, err := a.store(); err == nil {
				a.written(r, next, store)
			}
		}
	}
	if !a.outside(drain) {
		settle(true)
	}
}

// inputKey builds a stable key from principal and request ID that identifies an admitted input across resets and compactions.
func inputKey(principal authority.Principal, request string) string {
	return string(principal) + "\x00" + request
}

// keyed splits an input key into its principal and request ID, returning false if malformed.
func keyed(key string) (authority.Principal, string, bool) {
	principal, request, ok := strings.Cut(key, "\x00")
	return authority.Principal(principal), request, ok && principal != "" && request != ""
}

// keyOf returns the input key for an admission ledger row.
func keyOf(row authority.Admission) string {
	return inputKey(row.Principal, row.Request)
}

const (
	// epochInstance identifies this agent process in admission epochs (e.g. for doctor reports).
	epochInstance = "agent"
	// epochTries caps retries when another process startup retires the active epoch.
	epochTries = 3
)

// ledgerEpoch returns the current active epoch for the store, starting a new epoch if none exists.
func ledgerEpoch(ctx context.Context, store sessions.Store) (authority.Epoch, error) {
	epochs := store.Epochs()
	epoch, ok, err := epochs.CurrentEpoch(ctx)
	if err != nil || ok {
		return epoch, err
	}
	return epochs.BeginEpoch(ctx, epochInstance)
}

// fenced executes verb under the active epoch and retries if a concurrent epoch start causes ErrStaleEpoch.
func fenced[T any](ctx context.Context, store sessions.Store, verb func(epoch authority.Epoch) (T, error)) (T, error) {
	for tries := 1; ; tries++ {
		epoch, err := ledgerEpoch(ctx, store)
		if err != nil {
			var none T
			return none, err
		}
		out, err := verb(epoch)
		if err == nil || tries >= epochTries || !errors.Is(err, fault.ErrStaleEpoch) {
			return out, err
		}
	}
}

// principalOf returns the run's last surface principal, or the local client principal if none was set. Requires r.mu.
func (a *Agent) principalOf(r *run) authority.Principal {
	if r.principal != "" {
		return r.principal
	}
	return authority.PrincipalLocal.With(a.sessions.Key())
}

// principalFor returns the admission principal for a surface message, or empty if the message has no surface.
func (a *Agent) principalFor(message writing) authority.Principal {
	surface := strings.ToLower(strings.TrimSpace(message.surface))
	switch {
	case surface == "":
		return ""
	case message.picks:
		return authority.PrincipalMessaging.With(surface)
	}
	return authority.PrincipalLocal.With(a.sessions.Key())
}

// byline captures author metadata and original user text from the source surface so resumed turns preserve attribution and titles.
type byline struct {
	// Cleaned author metadata (zero for local window input).
	author tools.Author
	// typed is raw chat text for session titles, and written is unmodified user text without chat context wrappers.
	typed, written string
	// True for chat app messages where @ references are parsed only from typed.
	chat bool
	// True for a client send no client shows as a user message (session_display: display_kind "hidden").
	unshown bool
	// Text the session titler reads instead of the message, for a large paste.
	preview string
	// True for a message a live voice session delegated, which reaches the model after the live voice note (speech.LiveTurnNote).
	live bool
	// Recent spoken exchange of a live voice delegation, sent to the model with the note and never stored with the message.
	spoken string
	// True for a quiet wakeup whose linked chats see only its final reply, kept with its admission so a restart keeps it quiet.
	quietWake bool
	// Retained attachments and source of a chat message, kept with its admission (chatinputs.go), or nil.
	input *chatInput
	// Single-turn flags of a client send (finite.go).
	flags turnFlags
	// Idempotency key a message joining a running reply is admitted under, such as a chat message's platform ID, or empty for a fresh
	// one. It is never stored with the payload.
	request string
	// True for a message spoken in voice mode, whose turn runs on the voice helper model, and for one sent after the user cut off the
	// previous spoken reply, whose model text opens with the barge-in note naming the words of it the user had heard (heard). They
	// belong to the turn and are kept with its admission.
	voiced, cut bool
	heard       string
}

// payloadOf builds the admission payload containing model text, author byline, and any per-run settings or skills.
func payloadOf(text string, w *wants, from byline) map[string]any {
	payload := map[string]any{"text": text}
	// Preserve author attribution for turn resumption after restart.
	if from.author != (tools.Author{}) {
		payload["author"] = from.author
	}
	if from.typed != "" {
		payload["typed"] = from.typed
	}
	if from.written != "" && from.written != text {
		payload["written"] = from.written
	}
	if from.chat {
		payload["chat"] = true
	}
	// The presentation of a client send is committed with its admission, so a retried, queued or resumed turn applies the same.
	display := map[string]any{}
	if from.unshown {
		display["kind"] = displayHidden
	}
	if from.preview != "" {
		display["title_preview"] = from.preview
	}
	if len(display) > 0 {
		payload["display"] = display
	}
	if from.live {
		payload["voice_live"] = true
	}
	if from.spoken != "" {
		payload["voice_context"] = from.spoken
	}
	if from.quietWake {
		payload["quiet"] = true
	}
	if native := from.input.native(); native != nil {
		payload[nativeInputsKey] = native
	}
	if flags := from.flags.payload(); flags != nil {
		payload[flagsKey] = flags
	}
	if from.voiced {
		payload["voice_turn"] = true
	}
	if from.cut {
		payload["interrupted"] = true
		if from.heard != "" {
			payload["heard"] = from.heard
		}
	}
	if w == nil {
		return payload
	}
	if len(w.settings) > 0 {
		payload["settings"] = maps.Clone(w.settings)
	}
	if len(w.skills) > 0 {
		payload["skills"] = slices.Clone(w.skills)
	}
	return payload
}

// textIn returns the model text from an admitted payload, or empty if absent.
func textIn(payload *jsonx.Object) string {
	text, _ := payload.Value("text").(string)
	return text
}

// authorIn returns the cleaned author from a stored payload, or the zero value if absent.
func authorIn(payload *jsonx.Object) tools.Author {
	object, ok := payload.Value("author").(*jsonx.Object)
	if !ok {
		return tools.Author{}
	}
	var stored tools.Author
	if data, err := object.MarshalJSON(); err != nil || json.Unmarshal(data, &stored) != nil {
		return tools.Author{}
	}
	author, _ := tools.CleanAuthor(stored.ID, stored.Name, stored.Bot, stored.Hops, "")
	return author
}

// bylineIn extracts author and original text metadata from a stored payload.
func bylineIn(payload *jsonx.Object) byline {
	typed, _ := payload.Value("typed").(string)
	written, _ := payload.Value("written").(string)
	chat, _ := payload.Value("chat").(bool)
	from := byline{author: authorIn(payload), typed: typed, written: written, chat: chat}
	if display, ok := payload.Value("display").(*jsonx.Object); ok {
		kind, _ := display.Value("kind").(string)
		from.unshown = kind == displayHidden
		preview, _ := display.Value("title_preview").(string)
		from.preview = previewOf(preview)
	}
	from.live, _ = payload.Value("voice_live").(bool)
	if spoken, ok := payload.Value("voice_context").(string); ok && from.live {
		from.spoken = spokenOf(spoken)
	}
	from.quietWake, _ = payload.Value("quiet").(bool)
	from.input = chatInputIn(payload)
	from.flags = flagsIn(payload)
	from.voiced, _ = payload.Value("voice_turn").(bool)
	from.cut, _ = payload.Value("interrupted").(bool)
	if from.cut {
		from.heard, _ = payload.Value("heard").(string)
	}
	return from
}

// displayHidden is the one presentation kind a client may give a send: model-facing text no client shows as a user message.
const displayHidden = "hidden"

// Limits of a send's presentation fields, in characters.
const (
	previewLimit = 1000
	spokenLimit  = 6000
)

// previewOf trims a title preview to its limit, or returns "" for one that is only space.
func previewOf(preview string) string {
	if strings.TrimSpace(preview) == "" {
		return ""
	}
	return strs.Head(preview, previewLimit)
}

// spokenOf trims a live voice delegation's spoken context to its limit, or returns "" for one that is only space.
func spokenOf(spoken string) string {
	if spoken = strings.TrimSpace(spoken); spoken == "" {
		return ""
	}
	return strs.Head(spoken, spokenLimit)
}

// wantsIn extracts per-turn settings and skills from a stored payload, or returns nil if none are set.
func wantsIn(payload *jsonx.Object) *wants {
	var settings map[string]any
	if object, ok := payload.Value("settings").(*jsonx.Object); ok {
		if data, err := object.MarshalJSON(); err == nil && json.Unmarshal(data, &settings) != nil {
			settings = nil
		}
	}
	var skills []string
	if listed, ok := payload.Value("skills").([]any); ok {
		for _, name := range listed {
			if text, ok := name.(string); ok && text != "" {
				skills = append(skills, text)
			}
		}
	}
	if len(settings) == 0 && len(skills) == 0 {
		return nil
	}
	_, model := settings[agentconfig.Model]
	_, provider := settings[agentconfig.Provider]
	return &wants{settings: settings, skills: skills, routed: model || provider}
}

// admitIn records an input in the session's admission ledger under key and updates l with the row ID or error.
// Hosted room inputs failing with a non-refusal error are wrapped as unchecked so they never run without a membership check.
func admitIn(ctx context.Context, store sessions.Store, l *ledger, session, key string, payload map[string]any,
	hosted authority.MemberGuard) error {
	_, err := admitRow(ctx, store, l, session, key, payload, hosted)
	return err
}

// admitRow records key in the admission ledger like admitIn and also reports whether a row was created. It is false when the ledger
// already held the request, which is how a retried input is told from a new one.
func admitRow(ctx context.Context, store sessions.Store, l *ledger, session, key string, payload map[string]any,
	hosted authority.MemberGuard) (bool, error) {
	principal, request, _ := keyed(key)
	created := false
	row, err := fenced(ctx, store, func(epoch authority.Epoch) (authority.Admission, error) {
		row, made, err := store.Ledger().Admit(ctx, authority.Input{Epoch: epoch, Principal: principal, Session: session, Request: request,
			Payload: payload, Hosted: hosted})
		created = made
		return row, err
	})
	if err != nil {
		if hosted != nil && !refusedFor(err) {
			err = &unchecked{err}
		}
		l.kept(key, "", err)
		return false, err
	}
	l.kept(key, row.ID, nil)
	return created, nil
}

// admit queues an input in the admission ledger using the run's principal and the request ID from carries, or a fresh one. Requires
// r.mu.
func (a *Agent) admit(r *run, text string, from byline) string {
	return a.admitAs(r, text, "", from.request, nil, from)
}

// admitAs asynchronously records a message in the admission ledger using principal, request ID, and hosted guard, returning its input key. Requires r.mu.
func (a *Agent) admitAs(r *run, text string, principal authority.Principal, request string, hosted authority.MemberGuard,
	from byline) string {
	key := inputKey(cmp.Or(principal, a.principalOf(r)), authority.RequestID(request))
	payload := payloadOf(text, nil, from)
	if hosted != nil {
		// Keep hosted inputs marked unchecked until the ledger confirms membership.
		r.ledger.kept(key, "", &unchecked{errUnadmitted})
	}
	a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
		if err := admitIn(ctx, store, &r.ledger, r.sessionID(), key, payload, hosted); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not record session message")
		}
	})
	return key
}

// errUnadmitted indicates that an input was not recorded because the session store was unreachable.
var errUnadmitted = errors.New("The session store could not be reached, so the message was not recorded.")

// unchecked wraps an admission error when a hosted room membership check could not run, preventing execution without verification.
type unchecked struct{ error }

func (u *unchecked) Unwrap() error { return u.error }

// admitNow synchronously records an input in the admission ledger and waits for the result, returning the input key and any error. Caller must not hold run locks.
func (a *Agent) admitNow(r *run, principal authority.Principal, request, text string, w *wants, hosted authority.MemberGuard,
	from byline) (string, error) {
	key, _, err := a.admitted(r, principal, request, text, w, hosted, from)
	return key, err
}

// admitted records an input like admitNow and also reports whether the ledger created a row for it. It is false for a request the
// ledger already held, which is a retry of an input the session took before.
func (a *Agent) admitted(r *run, principal authority.Principal, request, text string, w *wants, hosted authority.MemberGuard,
	from byline) (string, bool, error) {
	key := inputKey(principal, authority.RequestID(request))
	payload := payloadOf(text, w, from)
	if hosted != nil {
		// Keep hosted inputs marked unchecked until the ledger confirms membership.
		r.ledger.kept(key, "", &unchecked{errUnadmitted})
	}
	type outcome struct {
		created bool
		err     error
	}
	done := make(chan outcome, 1)
	a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
		created, err := admitRow(ctx, store, &r.ledger, r.sessionID(), key, payload, hosted)
		done <- outcome{created: created, err: err}
	})
	// The agent lifetime bounds this wait so a cancelled write does not leak a pending row.
	if err := r.ledger.settled(a.ctx); err != nil {
		return key, false, err
	}
	select {
	case out := <-done:
		return key, out.created, out.err
	default:
		// Store unreachable, so nothing was written.
		_, err := a.store()
		err = cmp.Or(err, errUnadmitted)
		if hosted != nil {
			err = &unchecked{err}
		}
		r.ledger.kept(key, "", err)
		return key, false, err
	}
}

// rowOf returns the admission row ID or error for key, checking local state before querying the store.
func rowOf(ctx context.Context, store sessions.Store, l *ledger, session, key string) (string, error) {
	row, failure := l.known(key)
	if row != "" || failure != nil {
		return row, failure
	}
	principal, request, ok := keyed(key)
	if !ok {
		return "", nil
	}
	found, err := store.Ledger().Find(ctx, principal, session, request)
	if err != nil || found == nil {
		return "", nil
	}
	l.kept(key, found.ID, nil)
	return found.ID, nil
}

// cancelRow withdraws a queued row from the admission ledger, logging any failure without failing the caller.
func cancelRow(ctx context.Context, store sessions.Store, session, row string) {
	_, err := fenced(ctx, store, func(epoch authority.Epoch) (authority.Admission, error) {
		return store.Ledger().Cancel(ctx, epoch, row)
	})
	if err != nil {
		log.Debug().Str("session", session).Str("admission", row).Err(err).Msg("Could not withdraw message from session queue")
	}
}

// settleAdmission cancels a queued admission row when the message will not run as its own turn.
func (a *Agent) settleAdmission(r *run, admission string) {
	if admission == "" {
		return
	}
	a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
		defer r.ledger.forget(admission)
		session := r.sessionID()
		if row, _ := rowOf(ctx, store, &r.ledger, session, admission); row != "" {
			cancelRow(ctx, store, session, row)
		}
	})
}

// User-facing admission ledger refusal messages, each built on first use and the same error on every call.
var (
	errCutOff = sync.OnceValue(func() error {
		return lang.Errorf("A reply in this session was interrupted when icebath stopped. Send /continue to resume or /discard to drop it.")
	})
	// The queue capacity message is pluralized per language rules.
	errQueueFull = sync.OnceValue(func() error {
		return lang.Errorf("%s Try again once the current turn finishes.", lang.N(authority.QueueMax,
			"This session already has %d queued message, so this message was not queued.",
			"This session already has %d queued messages, so this message was not queued.", authority.QueueMax))
	})
	errSessionBusy = sync.OnceValue(func() error {
		return lang.Errorf("The session is busy with another turn or summary, so this message did not run. Try again once it finishes.")
	})
	// Room member refusal details come from the underlying error.
	errMemberRefused = sync.OnceValue(func() error { return lang.Errorf("The room refused this message: %s.", authority.MemberDetail) })
)

// refusalOf maps admission ledger errors to user-facing refusal errors.
func refusalOf(err error) error {
	if failed, ok := errors.AsType[*unchecked](err); ok {
		return lang.Errorf("Could not verify whether the room member is still allowed to reply, so the message did not run. %s",
			strs.Sentence(failed.error.Error()))
	}
	refusal, ok := fault.Refused(err)
	if !ok {
		return err
	}
	switch refusal.Reason {
	case fault.ReasonQueueFull:
		return errQueueFull()
	case fault.ReasonSessionBusy:
		return errSessionBusy()
	case fault.ReasonUnknownExecution:
		return errCutOff()
	case fault.ReasonPermissionDenied:
		if refusal.Is(authority.MemberRefused()) {
			return errMemberRefused()
		}
	}
	return err
}

// refusedFor reports whether err is an admission refusal (ending the turn) rather than a transient store error.
func refusedFor(err error) bool {
	if _, ok := errors.AsType[*unchecked](err); ok {
		return true
	}
	_, ok := fault.Refused(err)
	return ok
}

// worded wraps an error with a localized message while preserving the underlying error chain.
type worded struct {
	said string
	err  error
}

func (w *worded) Error() string { return w.said }
func (w *worded) Unwrap() error { return w.err }

// turnRefusal formats an admission refusal in the session or context language while preserving the error chain. Caller must not hold run locks.
func (a *Agent) turnRefusal(ctx context.Context, r *run, err error) error {
	return &worded{said: lang.Of(a.speaking(ctx, r)).Error(refusalOf(err)), err: err}
}

// cutOff returns interrupted admission rows waiting for resolution in the session, matching /continue and /discard.
func cutOff(ctx context.Context, store sessions.Store, session string) ([]authority.Admission, error) {
	return sessionsserver.LostTurns(ctx, store, session)
}

// blocked returns a localized refusal if the session has an interrupted turn waiting for resolution, and starts a background wait to resume the queue once resolved.
func (a *Agent) blocked(ctx context.Context, r *run) error {
	store, err := a.store()
	if err != nil {
		return err
	}
	cut, err := cutOff(ctx, store, r.sessionID())
	if err != nil {
		return err
	}
	if len(cut) == 0 {
		return nil
	}
	a.awaitResolved(r)
	return a.turnRefusal(ctx, r, errCutOff())
}

// awaitResolved watches store notifications in the background and kicks the run queue once all interrupted turns in the session are resolved.
func (a *Agent) awaitResolved(r *run) {
	r.mu.Lock()
	if r.awaiting {
		r.mu.Unlock()
		return
	}
	r.awaiting = true
	r.mu.Unlock()
	done := func() {
		r.mu.Lock()
		r.awaiting = false
		r.mu.Unlock()
	}
	// Clear awaiting and kick the queue atomically under r.mu.
	release := func() {
		r.mu.Lock()
		r.awaiting = false
		err := a.kick(r)
		r.mu.Unlock()
		if err != nil {
			log.Debug().Str("session", r.sessionID()).Err(err).Msg("Could not start queued input after interrupted turn resolved")
		}
	}
	wait := func() {
		// Only clear awaiting if release did not already clear it.
		resolved := false
		defer func() {
			if !resolved {
				done()
			}
		}()
		store, err := a.store()
		if err != nil {
			// Without a store to watch, kick waiting inputs so their turn surfaces the store error.
			resolved = true
			release()
			return
		}
		// Check after subscribing so no store update between check and subscribe is missed.
		changes, stop := store.Subscribe()
		defer stop()
		for a.holds(r) {
			cut, err := cutOff(a.ctx, store, r.sessionID())
			if err == nil && len(cut) == 0 {
				resolved = true
				release()
				return
			}
			watched := []string{r.sessionID()}
			for _, row := range cut {
				watched = append(watched, row.Session)
			}
			if !a.changeOf(changes, watched) {
				return
			}
		}
	}
	if !a.aside(wait) {
		done()
	}
}

// changeOf waits for a store notification affecting any session in watched, returning false on shutdown or channel close.
func (a *Agent) changeOf(changes <-chan []string, watched []string) bool {
	for {
		select {
		case <-a.ctx.Done():
			return false
		case ids, ok := <-changes:
			if !ok {
				return false
			}
			if len(ids) == 0 || slices.ContainsFunc(ids, func(id string) bool { return slices.Contains(watched, id) }) {
				return true
			}
		}
	}
}

// Continue handles /continue by resuming the first interrupted reply in the session.
func (a *Agent) Continue(ctx context.Context, id string) (string, error) {
	store, err := a.store()
	if err != nil {
		return "", err
	}
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	// The request language takes precedence over the session language.
	said := lang.Of(a.speaking(ctx, r))
	cut, err := cutOff(ctx, store, r.sessionID())
	if err != nil {
		return "", err
	}
	if len(cut) == 0 {
		// An interrupted turn already picked up on resume appears as active in the ledger.
		r.mu.Lock()
		resuming := r.life.resuming != ""
		r.mu.Unlock()
		if resuming {
			return said.T("The interrupted reply is already resuming."), nil
		}
		return said.T("This session has no interrupted reply to resume."), nil
	}
	// Resume only the first interrupted turn because the ledger rejects this if another turn is active.
	err = a.resume(ctx, store, r, cut[0])
	switch {
	case errors.Is(err, errResuming):
		return said.T("The interrupted reply is already resuming."), nil
	case err != nil:
		// Refusal text is formatted as a capitalized sentence while preserving the underlying error.
		return "", lang.Errorf("Couldn't resume the interrupted reply: %w", &worded{said: strs.Sentence(said.Error(refusalOf(err))), err: err})
	}
	return said.T("Resuming the interrupted reply."), nil
}

// handOn transfers queued messages from a released run to the session's next run without duplicating admitted rows.
func (a *Agent) handOn(r *run) {
	if err := r.ledger.settled(context.WithoutCancel(a.ctx)); err != nil {
		return
	}
	id := r.sessionID()
	var stored map[string]bool
	if store, err := a.store(); err == nil {
		if pending, err := store.Ledger().List(a.ctx, id, true); err == nil {
			stored = map[string]bool{}
			for _, row := range pending {
				stored[keyOf(row)] = true
			}
		}
	}
	r.mu.Lock()
	if len(r.queue) == 0 {
		r.mu.Unlock()
		return
	}
	// Without a store read, preserve admission keys to avoid duplicate execution.
	if stored != nil {
		for i := range r.queue {
			if q := &r.queue[i]; q.admission != "" && !stored[q.admission] {
				q.admission, q.carried = "", true
			}
		}
	}
	var kept []queued
	r.queue = slices.DeleteFunc(r.queue, func(q queued) bool {
		if q.idle {
			kept = append(kept, q)
		}
		return q.idle
	})
	// Keep remaining queued messages via leave. Messages being transferred are already removed from r.queue.
	a.leave(r)
	r.queue = nil
	r.publishQueue()
	if len(kept) == 0 {
		r.mu.Unlock()
		return
	}
	a.mu.Lock()
	a.left[id] = append(a.left[id], kept...)
	again := a.runs[id]
	a.mu.Unlock()
	r.mu.Unlock()
	if again != nil {
		a.restoreLeft(again, nil)
		return
	}
	if _, err := a.run(id); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Message queued during session release will run on next session activation")
	}
}

// serve recovers background subagents, marks interrupted turns from retired epochs, and resumes sessions with pending or interrupted ledger entries.
func (a *Agent) serve(ctx context.Context) {
	// Say once which step limit every reply of this server runs under (finish.go).
	a.logBudget()
	// Compose hands the session service over before the stores serve, so its absence is a fault of the build (errNoSessionService).
	if a.sessions.Service() == nil {
		log.Error().Msg("The session service was not handed to the sessions host, so first messages, runs, /rewind clone and /delete fail")
	}
	a.aside(func() { a.async.recover(ctx) })
	store, err := a.store()
	if err != nil {
		log.Warn().Err(err).Msg("Session store unavailable")
		return
	}
	admissions := store.Ledger()
	marked, err := fenced(ctx, store, func(epoch authority.Epoch) (int, error) { return admissions.Recover(ctx, epoch) })
	switch {
	case err != nil:
		log.Warn().Err(err).Msg("Could not recover turns from stopped icebath processes")
	case marked > 0:
		log.Info().Msgf("Recovered %s interrupted by stopped processes", strs.Count(marked, "turn"))
	}
	// Session ends an earlier server left are taken up once the sessions with queued work are open again (closes.go).
	defer a.rearmCloses(ctx, store)
	// Messages an earlier server kept in files because the store never recorded them join the queued work first (flush.go).
	a.replayInputs(ctx, store)
	targets, err := admissions.PendingTargets(ctx, authority.PendingStatuses(), nil)
	if err != nil {
		log.Warn().Err(err).Msg("Could not read interrupted turns after restart")
		return
	}
	seen := map[string]bool{}
	for _, target := range slices.Sorted(maps.Keys(targets)) {
		// Resume at the tip session where the conversation continues.
		tip, err := store.Tip(ctx, target)
		if err != nil || tip == "" {
			tip = target
		}
		if seen[tip] {
			continue
		}
		seen[tip] = true
		session, err := store.Get(ctx, tip)
		if err != nil {
			// A deleted session discards its pending inputs.
			continue
		}
		// Another concurrent process may claim the session first.
		if _, err := a.runOf(store, session); err != nil && !errors.As(err, new(*sessions.Elsewhere)) {
			log.Warn().Str("session", tip).Err(err).Msg("Could not recover session from stopped process")
		}
	}
}

// pickUp restores pending and interrupted inputs when a session starts on this process, holding stale queued inputs and auto-continuing eligible interrupted turns.
func (a *Agent) pickUp(ctx context.Context, store sessions.Store, r *run) {
	id := r.sessionID()
	// Starting the epoch before reading the ledger ensures turns from stopped processes appear as interrupted.
	if _, err := ledgerEpoch(ctx, store); err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Could not begin process epoch on session store")
	}
	pending, err := store.Ledger().List(ctx, id, true)
	if err != nil {
		a.restoreLeft(r, nil)
		return
	}
	// Restore locally held messages only if the store still has them pending, since another process may have sent them.
	waiting := map[string]bool{}
	for _, row := range pending {
		waiting[keyOf(row)] = true
	}
	a.restoreLeft(r, func(admission string) bool { return admission == "" || waiting[admission] })
	if len(pending) == 0 {
		return
	}
	r.mu.Lock()
	known := map[string]bool{}
	for _, q := range r.queue {
		known[q.admission] = true
	}
	for _, s := range r.steering {
		known[s.admission] = true
	}
	if r.redirect != nil {
		for _, s := range r.redirect.parts {
			known[s.admission] = true
		}
	}
	r.mu.Unlock()
	settings := a.config.In(r.profileName())
	enabled := settings.GetBool(sessionsconfig.AutoContinueEnabled)
	freshness := settings.GetDuration(sessionsconfig.AutoContinueFreshness)
	for _, row := range pending {
		if known[keyOf(row)] {
			continue
		}
		if strings.HasPrefix(row.Request, roomRequests) {
			letGoHosted(ctx, store, id, row)
			continue
		}
		switch row.Status {
		case authority.AdmissionQueued:
			// Requeue waiting messages, holding them in the queue if no longer fresh.
			fresh := enabled && time.Since(row.Created) <= freshness
			if err := a.requeue(ctx, store, r, row, fresh); err != nil {
				log.Warn().Str("session", id).Err(err).Msg("Could not requeue message from before restart")
			}
		case authority.AdmissionUnknown:
			started := row.Created
			if !row.Started.IsZero() {
				started = row.Started
			}
			// Turns that wrote their final answer before stopping only lost settlement. Chat-routed sessions settle via gateway obligations,
			// while unrouted sessions settle here.
			if cutAnswered(ctx, store, id, started) {
				if route, err := store.Routing().RouteFor(ctx, id); err == nil && route == nil {
					settleCutAnswered(ctx, store, id, row)
				}
				continue
			}
			if !enabled || time.Since(started) > freshness || row.Attempts >= settings.GetInt(sessionsconfig.AutoContinueAttempts) {
				continue
			}
			// Interrupted replies are not resumed at a boot that continues a restart loop. The session continues on its next message.
			// The gateway records this boot the first time a row would resume, so a boot with nothing to resume never lengthens the chain.
			if !a.resumes() {
				continue
			}
			if err := a.resume(ctx, store, r, row); err != nil {
				log.Warn().Str("session", id).Err(err).Msg("Could not resume an interrupted turn")
			}
		}
	}
}

// roomRequests prefixes request IDs for room-member replies created by the rooms runtime.
const roomRequests = "hosted:"

// letGoHosted cancels or resolves stale room-member admissions from an earlier process so the room runtime can retry them.
func letGoHosted(ctx context.Context, store sessions.Store, session string, row authority.Admission) {
	switch row.Status {
	case authority.AdmissionQueued:
		cancelRow(ctx, store, session, row.ID)
	case authority.AdmissionUnknown:
		_, err := fenced(ctx, store, func(epoch authority.Epoch) (authority.Admission, error) {
			return store.Ledger().ResolveUnknown(ctx, epoch, row.ID, row.Generation, "", nil)
		})
		if err != nil {
			log.Warn().Str("session", session).Str("admission", row.ID).Err(err).Msg("Could not resolve interrupted room member turn after restart")
		}
	}
}

// cutAnswered reports whether the transcript ends with a non-empty, tool-free assistant reply written at or after started.
func cutAnswered(ctx context.Context, store sessions.Store, session string, started time.Time) bool {
	messages, err := store.Messages(ctx, session, sessions.Model)
	if err != nil {
		return false
	}
	for _, m := range slices.Backward(messages) {
		if !conversed(m) {
			continue
		}
		return m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(m.GetToolCalls()) == 0 && strings.TrimSpace(m.GetText()) != "" &&
			m.GetTime() != nil && !m.GetTime().AsTime().Before(started)
	}
	return false
}

// settleCutAnswered resolves an interrupted turn that already wrote its final answer so the queue can advance.
func settleCutAnswered(ctx context.Context, store sessions.Store, session string, row authority.Admission) {
	_, err := fenced(ctx, store, func(epoch authority.Epoch) (authority.Admission, error) {
		return store.Ledger().ResolveUnknown(ctx, epoch, row.ID, row.Generation, "", nil)
	})
	if err != nil {
		log.Warn().Str("session", session).Str("admission", row.ID).Err(err).Msg("Could not settle turn that already wrote its answer before restart")
	}
}

// reclaimed stores the ledger row and fence returned by Reclaim.
type reclaimed struct {
	row   authority.Admission
	fence authority.Fence
}

// resume reclaims an interrupted turn, synthesizes any missing tool results, appends an interruption note, and restarts the turn in the session.
func (a *Agent) resume(ctx context.Context, store sessions.Store, r *run, row authority.Admission) error {
	key := keyOf(row)
	r.mu.Lock()
	if r.life.resuming == key {
		r.mu.Unlock()
		return errResuming
	}
	r.life.resuming = key
	r.mu.Unlock()
	// Allow retry if setup fails before the turn is queued.
	picked := false
	defer func() {
		if !picked {
			r.mu.Lock()
			r.life.resuming = ""
			r.mu.Unlock()
		}
	}()
	again, err := fenced(ctx, store, func(epoch authority.Epoch) (reclaimed, error) {
		taken, fence, err := store.Ledger().Reclaim(ctx, epoch, row.ID)
		return reclaimed{row: taken, fence: fence}, err
	})
	if err != nil {
		return err
	}
	c := &turnClaim{key: key, admission: again.row.ID, fence: again.fence, seq: again.row.Seq, wants: wantsIn(again.row.Payload),
		author: authorIn(again.row.Payload), flags: flagsIn(again.row.Payload)}
	if input := chatInputIn(again.row.Payload); input != nil {
		c.answers, c.asker = input.message(), input.asker()
	}
	c.voiced, _ = again.row.Payload.Value("voice_turn").(bool)
	// If setup fails before execution starts, mark the turn unknown again.
	giveBack := func() {
		if _, err := store.Ledger().MarkUnknown(context.WithoutCancel(ctx), c.fence, c.admission, nil); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not mark interrupted turn unknown again")
		}
	}
	r.writing.Lock()
	messages, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		r.writing.Unlock()
		giveBack()
		return err
	}
	var missing []*sessionsv1.Message
	// Trailing assistant message with unanswered read-only tool calls.
	var dangling *sessionsv1.Message
	if n := len(messages); n > 0 {
		last := messages[n-1]
		// The turn boundary is placed after the last existing message.
		c.mark = last.GetId()
		// Canonicalize trailing unanswered tool calls, synthesizing results for mutating tools or dropping read-only calls.
		cleaned := contexts.Canonical(messages, a.effectOf, time.Now())
		switch at := slices.Index(cleaned, last); {
		case at >= 0:
			missing = slices.Clone(cleaned[at+1:])
		case last.GetRole() == sessionsv1.Role_ROLE_ASSISTANT && len(last.GetToolCalls()) > 0:
			dangling = last
		}
	}
	if dangling != nil {
		if _, err := store.Deactivate(ctx, r.sessionID(), dangling.GetId()); err != nil {
			r.writing.Unlock()
			giveBack()
			return err
		}
	}
	missing = append(missing, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: resumeNote(r, c.flags), Display: "auto_continue"})
	if err := store.Append(ctx, r.sessionID(), missing...); err != nil {
		r.writing.Unlock()
		giveBack()
		return err
	}
	cfg := a.settings(r)
	r.mu.Lock()
	if dangling != nil {
		gone := contexts.Copy(dangling)
		gone.Display, gone.Removed = "hidden", true
		r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Changed{Changed: a.showMessage(cfg, gone)}})
	}
	for _, m := range missing {
		r.shown = max(r.shown, m.GetId())
		r.publish(messageEvent(a.showMessage(cfg, m)))
	}
	r.mu.Unlock()
	r.writing.Unlock()
	r.mu.Lock()
	r.life.resumed, r.reclaimed = key, c
	r.again, picked = true, true
	if r.busy {
		r.mu.Unlock()
		return nil
	}
	err = a.start(r)
	// If the run is released or shutting down, mark the reclaimed turn unknown again for /continue.
	idle := !r.busy
	if idle {
		r.again, r.life.resumed, r.life.resuming = false, "", ""
	}
	r.mu.Unlock()
	if idle {
		a.unstarted(r, key)
	}
	return err
}

// errResuming rejects a duplicate resume request for an already-resuming turn.
var errResuming = errors.New("The interrupted reply is already resuming.")

// effectOf returns the declared side-effect classification for tool, defaulting to MayChange if unknown.
func (a *Agent) effectOf(tool string) tools.Effect {
	if a.tools == nil {
		return tools.MayChange
	}
	if def, ok := a.tools.Def(tool); ok {
		return def.Effect
	}
	return tools.MayChange
}

// requeue restores a queued message from a previous process, holding it if stale and applying any saved per-run settings.
func (a *Agent) requeue(ctx context.Context, store sessions.Store, r *run, row authority.Admission, fresh bool) error {
	text, key := textIn(row.Payload), keyOf(row)
	if strings.TrimSpace(text) == "" {
		cancelRow(ctx, store, r.sessionID(), row.ID)
		return nil
	}
	w := wantsIn(row.Payload)
	// Display chat messages as originally written without prompt context wrappers.
	from := bylineIn(row.Payload)
	// A chat message runs after a restart only while its sender has access and its attachments are unchanged (chatinputs.go).
	media, refused := a.restoredInput(ctx, r, from.input)
	if refused != "" {
		cancelRow(ctx, store, r.sessionID(), row.ID)
		a.tell(r, refused)
		return nil
	}
	r.ledger.kept(key, row.ID, nil)
	display := cmp.Or(from.written, a.typedOf(a.ctx, r, text))
	r.mu.Lock()
	defer r.mu.Unlock()
	// A chat message is still the message it was: the reply answers it, a retraction finds it, and its sender is asked for approvals.
	r.push(queued{text: text, display: display, admission: key, ticket: a.initTurn(r, text), wants: w, auto: w != nil, byline: from,
		hidden: from.unshown, media: media, quiet: from.quietWake, voice: from.voiced, platform: from.input.message(),
		asker: from.input.asker(), waiting: from.input.injected()}.bargedIn().voiced())
	r.publishQueue()
	if !fresh {
		r.holdQueue(heldStopped, "")
	}
	return a.kick(r)
}

// typedOf returns the original user-typed display text for wrapped prompts (such as /init, planning, or goal kickoffs), or empty if unchanged.
func (a *Agent) typedOf(ctx context.Context, r *run, text string) string {
	if typed, ok := planTyped(text); ok {
		return typed
	}
	if typed, ok := initTyped(text); ok {
		return typed
	}
	if typed, ok := cutBarge(text); ok {
		return typed
	}
	if text == goalAlreadySeenKick {
		if g, err := a.loadGoal(ctx, r.sessionID()); err == nil && g != nil {
			return g.Goal
		}
	}
	return ""
}
