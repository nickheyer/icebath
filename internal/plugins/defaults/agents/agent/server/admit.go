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

	"github.com/nickheyer/icebath/v2/internal/contexts"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsserver "github.com/nickheyer/icebath/v2/internal/sessions/server"
	"github.com/nickheyer/icebath/v2/internal/tools"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// resumedNote is the user note that resume appends when it runs a turn again that was cut short when its process stopped.
const resumedNote = "[System note: Your previous turn was interrupted mid-run when icebath stopped. Continue it from where it left off.]"

// ledger makes a run's writes to the store in the order they were asked, outside the run's locks, for example its admissions or its
// notices.
type ledger struct {
	mu      sync.Mutex
	pending []func(ctx context.Context, store sessions.Store)
	running bool
	// Closed once the writes asked so far are made, for whoever waits on them. nil while nobody waits
	quiet chan struct{}
	// The row of the admission ledger each input admitted through these writes got, by the key the run knows the input by, and what the
	// admission ledger answered an input it did not admit. Both are read and written with mu held
	rows    map[string]string
	refused map[string]error
}

// settled waits until every write asked so far in the ledger is made.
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

// kept records what the admission ledger answered the input with the key: the row it admitted the input under, or why it did not. The
// answer takes the place of the one kept before.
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

// known returns the row the admission ledger admitted the input with the key under, and what it answered an input it did not admit.
// Both are empty for an input this ledger never admitted.
func (l *ledger) known(key string) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rows[key], l.refused[key]
}

// forget drops what the ledger knows of the input with the key, once the input left the queue or its turn settled.
func (l *ledger) forget(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.rows, key)
	delete(l.refused, key)
}

// writeAdmission writes the run's admission change after those asked before it, in the background where Close waits for it.
func (a *Agent) writeAdmission(r *run, write func(ctx context.Context, store sessions.Store)) {
	a.writeIn(&r.ledger, write)
}

// writeIn makes the write after every earlier write in the ledger, where no in-memory lock is held (outside), so the caller may hold the
// run's locks: in the background where Close waits for it, and while icebath closes at once in a caller that holds none. The writes left
// once Close waits for none are dropped.
func (a *Agent) writeIn(l *ledger, write func(ctx context.Context, store sessions.Store)) {
	l.mu.Lock()
	l.pending = append(l.pending, write)
	start := !l.running
	l.running = true
	l.mu.Unlock()
	if !start {
		return
	}
	// settle ends the writes once the ledger is empty, or drops the writes left, and releases whoever waits on them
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
				next(context.WithoutCancel(a.ctx), store)
			}
		}
	}
	if !a.outside(drain) {
		settle(true)
	}
}

// inputKey returns the key a run knows an admitted input by: the principal that sent it and its request id, which name its row of the
// admission ledger in the session it waits in. A key stays the same when a reset or a summary moves the queued input to the next session
// of the conversation, and every process that reads the row makes the same key from it.
func inputKey(principal authority.Principal, request string) string {
	return string(principal) + "\x00" + request
}

// keyed returns the principal and the request id an input key names, and false for a text no admission made.
func keyed(key string) (authority.Principal, string, bool) {
	principal, request, ok := strings.Cut(key, "\x00")
	return authority.Principal(principal), request, ok && principal != "" && request != ""
}

// keyOf returns the key of the input a ledger row holds.
func keyOf(row authority.Admission) string {
	return inputKey(row.Principal, row.Request)
}

const (
	// epochInstance names the runs of this process that write the admission ledger to a reader of the epochs, such as the doctor report
	epochInstance = "agent"
	// epochTries caps the writes one ledger verb makes when another begin of this process retired the epoch it read
	epochTries = 3
)

// ledgerEpoch returns the live epoch of this process on the store, and begins one when the process holds none. Beginning an epoch takes
// over the work of every process that stopped, so the turns those processes left started read as cut short after it.
func ledgerEpoch(ctx context.Context, store sessions.Store) (authority.Epoch, error) {
	epochs := store.Epochs()
	epoch, ok, err := epochs.CurrentEpoch(ctx)
	if err != nil || ok {
		return epoch, err
	}
	return epochs.BeginEpoch(ctx, epochInstance)
}

// fenced runs a ledger verb under the live epoch of this process, and again under the next live epoch when another begin of this
// process retired the epoch the verb ran under.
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

// principalOf returns who the run admits an input for that no entrance names: the sender the entrance last took a message from, and this
// process as a local client while no entrance named one. r.mu held.
func (a *Agent) principalOf(r *run) authority.Principal {
	if r.principal != "" {
		return r.principal
	}
	return authority.PrincipalLocal.With(a.sessions.Key())
}

// principalFor returns who sent a message from a surface: a chat app by its name, and a window, an editor or a command client as a local
// client of this process. It is empty for a message no surface sent, such as one a feature sends, which keeps the sender the run has.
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

// byline is who wrote an input and the words they wrote it in besides its text, as the entrance that took it gives them. The input's
// admission keeps it, so the turn picked up after icebath stopped names, titles and shows the input as before
type byline struct {
	// Who wrote it, cleaned, zero for the person at a window
	author tools.Author
	// The words a chat app's user typed alone, which the session's title is made from, and the message as they wrote it without what the
	// chat put above it for the model, such as other members' messages or the room's note, which the transcript shows and the hooks and
	// memory read (upstream title_user_message and persist_user_message). Empty where the text is those words
	typed, written string
	// It came from a chat app, so only the words its user typed alone attach what their @ references name
	chat bool
}

// payloadOf returns the payload an input is admitted with: the text its turn sends the model, who wrote it and in what words when an
// entrance named them, and, for the message of a run that asks settings or skills of its turn, those settings and skills, so the turn
// picked up after icebath stopped runs with them again.
func payloadOf(text string, w *wants, from byline) map[string]any {
	payload := map[string]any{"text": text}
	// Who wrote the input, so the turn picked up after icebath stopped names them again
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

// textIn returns the text an admitted input sends the model, empty when its payload has none.
func textIn(payload *jsonx.Object) string {
	text, _ := payload.Value("text").(string)
	return text
}

// authorIn returns who wrote a stored input, cleaned as every author handed over is, and the zero author when its payload names nobody.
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

// bylineIn returns who wrote a stored input and the words they wrote it in, zero for a payload that names neither.
func bylineIn(payload *jsonx.Object) byline {
	typed, _ := payload.Value("typed").(string)
	written, _ := payload.Value("written").(string)
	chat, _ := payload.Value("chat").(bool)
	return byline{author: authorIn(payload), typed: typed, written: written, chat: chat}
}

// wantsIn returns what a stored input asks of its turn: the settings and the skills its run gave it, and nil when it asks nothing. A run
// that names a model or a provider routes its turn, as the run's request does.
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

// admitIn admits one input to the admission ledger of the session under the key, with its payload and, for the input of a room member,
// behind the member check of the room, and keeps in l what the ledger answered: the row, or why it did not admit the input. It returns
// why. The input of a room member the ledger did not admit for any reason but a refusal is kept as unchecked, so it never runs without
// its member check.
func admitIn(ctx context.Context, store sessions.Store, l *ledger, session, key string, payload map[string]any,
	hosted authority.MemberGuard) error {
	principal, request, _ := keyed(key)
	row, err := fenced(ctx, store, func(epoch authority.Epoch) (authority.Admission, error) {
		row, _, err := store.Ledger().Admit(ctx, authority.Input{Epoch: epoch, Principal: principal, Session: session, Request: request,
			Payload: payload, Hosted: hosted})
		return row, err
	})
	if err != nil {
		if hosted != nil && !refusedFor(err) {
			err = &unchecked{err}
		}
		l.kept(key, "", err)
		return err
	}
	l.kept(key, row.ID, nil)
	return nil
}

// admit admits the message sent to the session to the admission ledger for the sender the run has, under a fresh request id, as admitAs
// does for a message whose run names nobody. r.mu held.
func (a *Agent) admit(r *run, text string, from byline) string {
	return a.admitAs(r, text, "", "", nil, from)
}

// admitAs admits the message sent to the session to the admission ledger, so the process that takes the session up knows about a
// message that waited its turn or a turn that was cut short when its process stopped: for the principal, under the request id and behind
// the member check of a room that the run that sent the message gives, which a room member's reply has, and for the sender the run has
// under a fresh request id where the run gives none. It returns the key the run knows the message by. The write is made after the run's
// earlier admission writes and outside its locks, and what the ledger answered reaches the message's turn: a refusal is that turn's
// refusal. r.mu held.
func (a *Agent) admitAs(r *run, text string, principal authority.Principal, request string, hosted authority.MemberGuard,
	from byline) string {
	key := inputKey(cmp.Or(principal, a.principalOf(r)), authority.RequestID(request))
	payload := payloadOf(text, nil, from)
	if hosted != nil {
		// Until the ledger answers, the input of a room member stands unchecked, so a write the store never made never lets it run without
		// its member check
		r.ledger.kept(key, "", &unchecked{errUnadmitted})
	}
	a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
		if err := admitIn(ctx, store, &r.ledger, r.sessionID(), key, payload, hosted); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not record the message sent to the session")
		}
	})
	return key
}

// errUnadmitted is why an input waits without its row of the admission ledger when the ledger made no write for it.
var errUnadmitted = errors.New("The session store could not be reached, so the message was not recorded.")

// unchecked is why the ledger did not admit the input of a room member when it did not refuse it: the member check the admission runs
// could not run, or the store made no write. Such an input never runs without its member check, so its turn ends with this as the turn of
// an input the ledger refused ends with the refusal.
type unchecked struct{ error }

func (u *unchecked) Unwrap() error { return u.error }

// admitNow admits one input to the admission ledger for the principal under the request id, minted with authority.RequestID(request) so
// an empty one gets a new id, behind the member check hosted of a room when it is set, as for the message of a room member's reply,
// after every admission write the run asked before it, and waits for the answer. It returns the key the run knows the input by and what
// the ledger answered, which admitIn also kept for the input's turn. The caller holds none of the run's locks.
func (a *Agent) admitNow(r *run, principal authority.Principal, request, text string, w *wants, hosted authority.MemberGuard,
	from byline) (string, error) {
	key := inputKey(principal, authority.RequestID(request))
	payload := payloadOf(text, w, from)
	if hosted != nil {
		// Until the ledger answers, the input of a room member stands unchecked, as admitAs has it
		r.ledger.kept(key, "", &unchecked{errUnadmitted})
	}
	done := make(chan error, 1)
	a.writeAdmission(r, func(ctx context.Context, store sessions.Store) {
		done <- admitIn(ctx, store, &r.ledger, r.sessionID(), key, payload, hosted)
	})
	// The process's own lifetime bounds the wait, so a sender that stops waiting never leaves a row behind that its message does not hold
	if err := r.ledger.settled(a.ctx); err != nil {
		return key, err
	}
	select {
	case err := <-done:
		return key, err
	default:
		// The ledger made no write, because the store could not be reached
		_, err := a.store()
		err = cmp.Or(err, errUnadmitted)
		if hosted != nil {
			err = &unchecked{err}
		}
		r.ledger.kept(key, "", err)
		return key, err
	}
}

// rowOf returns the row of the admission ledger the input with the key holds in the session, and what the ledger answered when it did not
// admit the input. The row is the one the run's own admission got, otherwise the one the store keeps for the input's sender and request
// id, which a message carried from another run or a process that stopped holds. Both are empty for an input the ledger does not have.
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

// cancelRow withdraws the queued row from the admission ledger. A row that already left the queue stays as it is, and a failure is only
// logged, because the input left the run either way.
func cancelRow(ctx context.Context, store sessions.Store, session, row string) {
	_, err := fenced(ctx, store, func(epoch authority.Epoch) (authority.Admission, error) {
		return store.Ledger().Cancel(ctx, epoch, row)
	})
	if err != nil {
		log.Debug().Str("session", session).Str("admission", row).Err(err).Msg("Could not withdraw a message from the session queue")
	}
}

// settleAdmission withdraws the message with the key from the admission ledger, for a message that will not run as a turn of its own:
// one taken out or changed, one the agent read as guidance for the running reply, or one a run that ended no longer waits for. An empty
// key was never admitted and withdraws nothing.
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

// Refusals of the admission ledger as the person who sent the input reads them
var (
	errCutOff = lang.Errorf("A reply in this session was cut off when icebath stopped, so the session waits for you. Send /continue to pick " +
		"the reply up where it stopped, or /discard to drop it.")
	// The cap of the queue is a count, so its first sentence takes the words each language gives that count
	errQueueFull = lang.Errorf("%s Send it again once the session catches up.", lang.N(authority.QueueMax,
		"This session already has %d message waiting for its turn, so this one was not queued.",
		"This session already has %d messages waiting for their turns, so this one was not queued.", authority.QueueMax))
	errSessionBusy = lang.Errorf("The session is busy with another turn or a summary, so this message did not run. Send it again once that " +
		"finishes.")
	// The words carry the detail of the member refusal, which the room reads from the failure of its member's run
	errMemberRefused = lang.Errorf("The room refused this message: %s.", authority.MemberDetail)
)

// refusalOf returns the refusal of the admission ledger in the words a person reads: a full queue, a busy session, a turn cut short that
// waits to be resolved and a room member the member check of the room refused each in words of their own, the input of a room member
// whose member check could not run in words that say so and why, and any other refusal or failure as it is.
func refusalOf(err error) error {
	if failed, ok := errors.AsType[*unchecked](err); ok {
		return lang.Errorf("The room could not check that its member may still answer, so the message did not run. %s",
			strs.Sentence(failed.error.Error()))
	}
	refusal, ok := fault.Refused(err)
	if !ok {
		return err
	}
	switch refusal.Reason {
	case fault.ReasonQueueFull:
		return errQueueFull
	case fault.ReasonSessionBusy:
		return errSessionBusy
	case fault.ReasonUnknownExecution:
		return errCutOff
	case fault.ReasonPermissionDenied:
		if refusal.Is(authority.MemberRefused()) {
			return errMemberRefused
		}
	}
	return err
}

// refusedFor reports whether err is a refusal of the admission ledger, which the input's turn ends with, rather than a failure of the
// store, which leaves the input to run without its row. The input of a room member the ledger did not admit is refused too, as it never
// runs without the member check its admission makes.
func refusedFor(err error) bool {
	if _, ok := errors.AsType[*unchecked](err); ok {
		return true
	}
	_, ok := fault.Refused(err)
	return ok
}

// worded is an error said in the language of the session it ended a turn of, which keeps the error it says in its chain.
type worded struct {
	said string
	err  error
}

func (w *worded) Error() string { return w.said }
func (w *worded) Unwrap() error { return w.err }

// turnRefusal returns the refusal of the admission ledger for an input in the words its session speaks, the words of the context it was
// sent in when that names a language, with the refusal kept in its chain. The caller holds none of the run's locks.
func (a *Agent) turnRefusal(ctx context.Context, r *run, err error) error {
	return &worded{said: lang.Of(a.speaking(ctx, r)).Error(refusalOf(err)), err: err}
}

// cutOff returns the inputs whose turns were cut short in the conversation of the session and wait to be resolved, in their order: the
// same list the Lost listing, /discard and /continue read, so they agree on which turns hold the session.
func cutOff(ctx context.Context, store sessions.Store, session string) ([]authority.Admission, error) {
	return sessionsserver.LostTurns(ctx, store, session)
}

// blocked refuses a message to a session with a turn that was cut short when its process stopped, until that turn is picked up or dropped.
// The refusal is in the words the session speaks, as turnRefusal gives them, with errCutOff in its chain. The run then waits for that turn
// to be resolved, and starts what waits in its queue once it is. It reads the store outside the run's lock.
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
	return a.turnRefusal(ctx, r, errCutOff)
}

// awaitResolved waits in the background for the turns cut short that hold the session's queue to be resolved, by /continue, by /discard
// or by another process, and then starts the turn of what waits in the queue, so the messages behind a discarded turn run without a new
// message. Until then the run starts no turn of an admitted input. The wait reads the ledger again each time the store says the session
// or the session of a turn that holds it changed. One wait runs for a run at a time, and it ends with the run or with icebath.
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
	// Ends the hold and starts what waits in one hold of the run's lock, so no look between them finds a message nothing starts
	release := func() {
		r.mu.Lock()
		r.awaiting = false
		err := a.kick(r)
		r.mu.Unlock()
		if err != nil {
			log.Debug().Str("session", r.sessionID()).Err(err).Msg("Could not start what waited behind a turn cut short")
		}
	}
	wait := func() {
		// A wait that started the queue ended its hold itself, and a later wait may hold the run by then
		resolved := false
		defer func() {
			if !resolved {
				done()
			}
		}()
		store, err := a.store()
		if err != nil {
			// With no store to watch, what waits starts, and its turn tells why the store can't be had
			resolved = true
			release()
			return
		}
		// The look comes after the subscription, so a change made between them is never missed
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

// changeOf waits for a store change that names one of the sessions, or may concern any of them, and reports false once icebath closes or
// the store stops telling changes.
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

// Continue handles /continue. The reply that was cut off when icebath stopped continues where it stopped, the same way a fresh reply that
// was cut off continues automatically when its session is taken up.
func (a *Agent) Continue(ctx context.Context, id string) (string, error) {
	store, err := a.store()
	if err != nil {
		return "", err
	}
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	// The answers speak the language of the request, or the session language when the request does not carry one
	said := lang.Of(a.speaking(ctx, r))
	cut, err := cutOff(ctx, store, r.sessionID())
	if err != nil {
		return "", err
	}
	if len(cut) == 0 {
		// A turn cut short that the run took again, such as one the run picked up as it took the session, reads as running in the ledger
		r.mu.Lock()
		resuming := r.life.resuming != ""
		r.mu.Unlock()
		if resuming {
			return said.T("The interrupted reply is already resuming."), nil
		}
		return said.T("This session has no interrupted reply to resume."), nil
	}
	// The first turn cut short continues. The ledger continues it only while no other turn of the session waits, which it refuses
	err = a.resume(ctx, store, r, cut[0])
	switch {
	case errors.Is(err, errResuming):
		return said.T("The interrupted reply is already resuming."), nil
	case err != nil:
		// The refusal is worded as a sentence of the same language, and keeps the refusal in its chain
		return "", lang.Errorf("Couldn't resume the interrupted reply: %w", &worded{said: strs.Sentence(said.Error(refusalOf(err))), err: err})
	}
	return said.T("Resuming the interrupted reply."), nil
}

// handOn moves the messages waiting in the released run's queue to the session's next run, so each message runs once wherever it runs. Once
// the run's admission writes are made, a message that the store keeps goes under its stored record, and a message with a record that the
// store refused, because the session was given up first, is recorded again where it goes. Messages sent after a run was released for lack
// of work run in their turn in the session taken up again at once. The rest is kept until the session runs again, the same way leave keeps
// the messages sent to a closed session.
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
	// Without a store read, every message keeps its record, so no message ever runs twice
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
	// The rest is kept the way a closed session keeps the messages sent to it. The messages that continue at once already left the queue, so
	// leave does not keep them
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
		log.Warn().Str("session", id).Err(err).Msg("A message sent while the session was being released waits until the session runs again")
	}
}

// serve runs when a server starts and takes up the work that gone processes left behind. Background subagents that those processes left are
// reported to their sessions, the turns that the retired epochs left started are cut short, and every session with an input of the
// admission ledger that waits, runs or was cut short is taken over and picked up when no live process runs it.
func (a *Agent) serve(ctx context.Context) {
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
		log.Warn().Err(err).Msg("Could not take over the turns of icebath processes that stopped")
	case marked > 0:
		log.Info().Msgf("Found %s that stopped processes cut short", strs.Count(marked, "turn"))
	}
	targets, err := admissions.PendingTargets(ctx, authority.PendingStatuses(), nil)
	if err != nil {
		log.Warn().Err(err).Msg("Could not read the turns cut short when icebath stopped")
		return
	}
	seen := map[string]bool{}
	for _, target := range slices.Sorted(maps.Keys(targets)) {
		// Each session is taken up in the tip session, where its conversation continues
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
			// A session that is gone took what was sent to it with it
			continue
		}
		// Another process starting now may take it first, which leaves it to that process
		if _, err := a.runOf(store, session); err != nil && !errors.As(err, new(*sessions.Elsewhere)) {
			log.Warn().Str("session", tip).Err(err).Msg("Could not take up a session whose icebath stopped")
		}
	}
}

// pickUp picks up the work waiting for turns in a session that this process just took. Messages that waited their turn queue again and are
// held when they are no longer fresh. A turn cut short continues when it is fresh and the settings allow it, and otherwise waits for
// /continue. The input of a room member that no run here holds is left to the room, as letGoHosted does.
func (a *Agent) pickUp(ctx context.Context, store sessions.Store, r *run) {
	id := r.sessionID()
	// The epoch of this process begins before the ledger is read, so the turns a process that stopped left started read as cut short
	if _, err := ledgerEpoch(ctx, store); err != nil {
		log.Debug().Str("session", id).Err(err).Msg("Could not begin the epoch of this process on the session store")
	}
	pending, err := store.Ledger().List(ctx, id, true)
	if err != nil {
		a.restoreLeft(r, nil)
		return
	}
	// The messages this process kept for the session when it released the session come back only while the store still waits on them,
	// because a process that took the session meanwhile may have sent them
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
			// A message that waited its turn is sent again, and held for the user when it is no longer fresh, never dropped
			fresh := enabled && time.Since(row.Created) <= freshness
			if err := a.requeue(ctx, store, r, row, fresh); err != nil {
				log.Warn().Str("session", id).Err(err).Msg("Could not queue again a message sent before icebath stopped")
			}
		case authority.AdmissionUnknown:
			started := row.Created
			if !row.Started.IsZero() {
				started = row.Started
			}
			// A turn that wrote its answer before its process stopped lost only its settlement, so it never runs again: the chat app that
			// talks to the session keeps the answer as owed to its chat and settles the turn as the chat comes back
			// (internal/gateway/obligations.go crashLeft), and the turn of a session no chat app talks to is settled here
			if cutAnswered(ctx, store, id, started) {
				if route, err := store.Routing().RouteFor(ctx, id); err == nil && route == nil {
					settleCutAnswered(ctx, store, id, row)
				}
				continue
			}
			if !enabled || time.Since(started) > freshness || row.Attempts >= settings.GetInt(sessionsconfig.AutoContinueAttempts) {
				continue
			}
			if err := a.resume(ctx, store, r, row); err != nil {
				log.Warn().Str("session", id).Err(err).Msg("Could not resume an interrupted turn")
			}
		}
	}
}

// roomRequests starts the request id of every input a room member's reply sends, which the rooms runtime makes from the reply's try.
const roomRequests = "hosted:"

// letGoHosted leaves to the room the input of a room member that a process which took the session before this one left in the ledger of
// the session. The member check its admission ran lived in that process, so the input never runs again here: a queued one leaves the
// queue, and a turn of one that was cut short is resolved with no notice of its own, so it holds the queue of the session for no turn.
// The room runs the try of the reply again, or takes the run of that try up, through a message of its own.
func letGoHosted(ctx context.Context, store sessions.Store, session string, row authority.Admission) {
	switch row.Status {
	case authority.AdmissionQueued:
		cancelRow(ctx, store, session, row.ID)
	case authority.AdmissionUnknown:
		_, err := fenced(ctx, store, func(epoch authority.Epoch) (authority.Admission, error) {
			return store.Ledger().ResolveUnknown(ctx, epoch, row.ID, row.Generation, "", nil)
		})
		if err != nil {
			log.Warn().Str("session", session).Str("admission", row.ID).Err(err).Msg("Could not resolve the turn of a room member that was " +
				"cut short when icebath stopped")
		}
	}
}

// cutAnswered reports whether the transcript of the session ends with the answer of a turn that last started at the time given: its last
// message from the user, the assistant or a tool is the assistant's, with text and no tool call, written at or after that time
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

// settleCutAnswered ends for good a turn cut short after it wrote its answer, so nothing runs it again and the queue of the session can
// claim again. The transcript ends closed with the answer, so the ledger writes no boundary
func settleCutAnswered(ctx context.Context, store sessions.Store, session string, row authority.Admission) {
	_, err := fenced(ctx, store, func(epoch authority.Epoch) (authority.Admission, error) {
		return store.Ledger().ResolveUnknown(ctx, epoch, row.ID, row.Generation, "", nil)
	})
	if err != nil {
		log.Warn().Str("session", session).Str("admission", row.ID).Err(err).Msg("Could not settle a turn that wrote its answer before " +
			"icebath stopped")
	}
}

// reclaimed is the answer of Reclaim: the row of the turn started again and the fence its writes present.
type reclaimed struct {
	row   authority.Admission
	fence authority.Fence
}

// resume runs a turn cut short again in the session: the admission ledger starts its row again under this process, tool calls that the turn
// left without results get results that say what may have become of them, or leave the transcript when they all only read, a note tells
// the model the turn was interrupted, and the turn continues with what its run asked of it.
// A turn the ledger can't start again, because another turn of the session runs, is cut short too or belongs to a live process, is refused
// with the ledger's reason. A turn taken again that no turn of the run will run, because the run was let go of or icebath closes, is cut
// short again.
func (a *Agent) resume(ctx context.Context, store sessions.Store, r *run, row authority.Admission) error {
	key := keyOf(row)
	r.mu.Lock()
	if r.life.resuming == key {
		r.mu.Unlock()
		return errResuming
	}
	r.life.resuming = key
	r.mu.Unlock()
	// A turn that could not be picked up may be tried again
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
		author: authorIn(again.row.Payload)}
	// A turn taken again that can't go on is cut short again, so /continue can pick it up later
	giveBack := func() {
		if _, err := store.Ledger().MarkUnknown(context.WithoutCancel(ctx), c.fence, c.admission, nil); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("Could not mark an interrupted turn cut short again")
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
	// A reply the turn ended on whose calls got no results, which the transcript drops because each only read
	var dangling *sessionsv1.Message
	if n := len(messages); n > 0 {
		last := messages[n-1]
		// What the continued turn writes comes after the last message it found, where its boundary replaces one it wrote
		c.mark = last.GetId()
		// The trailing calls with no results are settled as every replay of the history settles them, so the model never calls them again
		// unasked: each call gets the result that says what may have become of it while one of them may have changed something, and a
		// reply whose calls all only read leaves the transcript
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
	missing = append(missing, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: resumedNote, Display: "auto_continue"})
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
	// A run let go of, or icebath closing, starts no turn, so the turn taken again is cut short again and waits for /continue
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

// errResuming refuses a turn cut short that is already being picked up.
var errResuming = errors.New("The reply that was cut off goes on already.")

// effectOf returns what running the tool does to the world, as its definition says. A tool no plugin registers may have changed
// something, as nothing is known of it, and so may every tool of an agent with no tools
func (a *Agent) effectOf(tool string) tools.Effect {
	if a.tools == nil {
		return tools.MayChange
	}
	if def, ok := a.tools.Def(tool); ok {
		return def.Effect
	}
	return tools.MayChange
}

// requeue queues a message again that was waiting its turn when its process stopped, shown in the words the user typed, under its row of
// the admission ledger. The message is sent in its turn when it is fresh, and otherwise held for the user to send or take out. A message
// a run sent with settings of its own takes them for its turn again. A row with no text to send leaves the queue.
func (a *Agent) requeue(ctx context.Context, store sessions.Store, r *run, row authority.Admission, fresh bool) error {
	text, key := textIn(row.Payload), keyOf(row)
	if strings.TrimSpace(text) == "" {
		cancelRow(ctx, store, r.sessionID(), row.ID)
		return nil
	}
	r.ledger.kept(key, row.ID, nil)
	w := wantsIn(row.Payload)
	// A chat app's message is shown as its user wrote it, without what the chat put above it for the model
	from := bylineIn(row.Payload)
	display := cmp.Or(from.written, a.typedOf(a.ctx, r, text))
	r.mu.Lock()
	defer r.mu.Unlock()
	r.push(queued{text: text, display: display, admission: key, ticket: a.initTurn(r, text), wants: w, auto: w != nil, byline: from})
	r.publishQueue()
	if !fresh {
		r.holdQueue(heldStopped, "")
	}
	return a.kick(r)
}

// typedOf returns the text the user typed for a message that the agent sends the model in other words. The queue, the transcript and the
// title show this text in place of the sent text: the command for a planning turn or for /init, the words spoken after a reply was cut off,
// or the goal text for a goal kickoff. It returns an empty string when the agent sends the message unchanged.
func (a *Agent) typedOf(ctx context.Context, r *run, text string) string {
	if typed, ok := planTyped(text); ok {
		return typed
	}
	if typed, ok := initTyped(text); ok {
		return typed
	}
	if typed, ok := strings.CutPrefix(text, speechInterrupted+"\n\n"); ok {
		return typed
	}
	if text == goalAlreadySeenKick {
		if g, err := a.loadGoal(ctx, r.sessionID()); err == nil && g != nil {
			return g.Goal
		}
	}
	return ""
}
