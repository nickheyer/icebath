package engine

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

const (
	// Share below the trigger where the provider's count starts a summary in the background
	prepareBand = 0.12
	// Wait after a background summary failed before another starts
	failedPassBackoff = 60 * time.Second
)

// Message as a background summary saw it: its shape, its durable id and a digest of its text where no id vouches for it
type identity struct{ shape, uid, digest string }

func identityOf(m *sessionsv1.Message) identity {
	var shape strings.Builder
	shape.WriteString(contexts.Role(m) + "|" + m.GetToolCallId() + "|" + m.GetToolName())
	for _, call := range m.GetToolCalls() {
		shape.WriteString("|" + call.GetId() + ":" + call.GetName())
	}
	id := identity{shape: shape.String(), uid: m.GetUid()}
	if id.uid == "" {
		sum := sha256.Sum256([]byte(contexts.Text(m) + "\x00" + argumentsText(m)))
		id.digest = hex.EncodeToString(sum[:])
	}
	return id
}

// Arguments of every call of a reply, run together
func argumentsText(m *sessionsv1.Message) string {
	var b strings.Builder
	for _, c := range m.GetToolCalls() {
		b.WriteString(c.GetArguments())
	}
	return b.String()
}

// Window a background summary covers: the session, its bounds and the messages up to its end
type window struct {
	session    string
	start, end int
	identities []identity
}

// Why the window can't replace the middle of the messages with the head ending at start, empty when it can
func (w window) mismatch(messages []*sessionsv1.Message, session string, start int) string {
	switch {
	case w.session != session:
		return "another session"
	case w.start != start:
		return fmt.Sprintf("head moved (%d -> %d)", w.start, start)
	case w.end > len(messages):
		return "transcript shorter than the prepared window"
	}
	for i := 0; i < min(len(w.identities), len(messages)); i++ {
		was, now := w.identities[i], identityOf(messages[i])
		switch {
		case now.shape != was.shape:
			return fmt.Sprintf("message %d changed shape", i)
		case was.uid != "" && now.uid != "":
			if was.uid != now.uid {
				return fmt.Sprintf("message %d is a different message (rewound or branched)", i)
			}
		case was.digest != now.digest:
			return fmt.Sprintf("message %d changed and has no durable id to vouch for it", i)
		}
	}
	return ""
}

// Summary a background pass made, with the window it covers and what its calls left: the model that answered, a summarising model that
// failed before the main model stood in and how, and the figures of its calls
type preparedSummary struct {
	window
	summary        string
	body           string
	model          string
	auxFailedModel string
	auxFailure     string
	record         contexts.Record
}

// Background pass running, cancelled when what it covers is no longer wanted
type pass struct {
	window
	cancel context.CancelFunc
	done   chan struct{}
	mu     sync.Mutex
	reason string
	// Progress and prompt reading of the compaction waiting on the pass, which its summary call feeds
	progress func()
	reading  func(spent time.Duration)
}

func (p *pass) stop(reason string) {
	p.mu.Lock()
	if p.reason == "" {
		p.reason = reason
	}
	p.mu.Unlock()
	p.cancel()
}

func (p *pass) touch() {
	p.mu.Lock()
	progress := p.progress
	p.mu.Unlock()
	if progress != nil {
		progress()
	}
}

func (p *pass) read(spent time.Duration) {
	p.mu.Lock()
	reading := p.reading
	p.mu.Unlock()
	if reading != nil {
		reading(spent)
	}
}

// Summaries prepared ahead of the next compaction of one session
type preparedState struct {
	mu         sync.Mutex
	entry      *preparedSummary
	pending    *pass
	retryAfter time.Time
	// A memory provider hands compactions context of its own, which a summary prepared without it would lack
	needsMemory bool
	boundaries  int
}

// Drops the summary prepared and stops a pass running
func (p *preparedState) discard(reason string) {
	p.mu.Lock()
	entry, pending := p.entry, p.pending
	p.entry, p.pending = nil, nil
	if entry != nil || pending != nil {
		p.boundaries++
	}
	p.mu.Unlock()
	if pending != nil {
		pending.stop("session_boundary")
	}
	var dropped *window
	switch {
	case entry != nil:
		dropped = &entry.window
	case pending != nil:
		dropped = &pending.window
	}
	if dropped != nil {
		running := " (pass running)"
		if entry != nil {
			running = ""
		}
		log.Info().Msgf("prepared compaction: dropped session=%s window=%d-%d reason=%s%s",
			dropped.session, dropped.start, dropped.end, reason, running)
	}
}

// Whether no pass may start now for the session
func (c *compressor) prepareBlocked(env *contexts.Env, origin string) bool {
	st := c.prepared
	if st == nil || !c.s.enabled || c.s.micro || env.Native {
		return true
	}
	st.mu.Lock()
	needsMemory, retryAfter := st.needsMemory, st.retryAfter
	st.mu.Unlock()
	if needsMemory || origin == "turn-end" && env.Ending {
		return true
	}
	if c.awaitingReal || c.fallbackStreak >= 2 {
		return true
	}
	floor := int(float64(c.threshold) * (1 - prepareBand))
	if c.lastPrompt <= 0 || c.threshold <= 0 || c.lastPrompt < floor {
		return true
	}
	return time.Now().Before(c.cooldownUntil) || time.Now().Before(retryAfter)
}

// Starts summarising the middle in the background once the session nears the trigger and no summary is prepared yet
func (c *compressor) Prepare(ctx context.Context, env *contexts.Env, messages []*sessionsv1.Message, origin string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.prepareBlocked(env, origin) {
		return
	}
	st := c.prepared
	st.mu.Lock()
	busy := st.pending != nil || st.entry != nil
	st.mu.Unlock()
	if busy {
		return
	}
	working, _ := c.pruneResults(messages, c.s.protectLast, c.tailBudget, pruneMinChars)
	working = dropBlankEchoes(working)
	start, end := c.middle(working)
	if start >= end {
		return
	}
	worker := c.worker(env)
	scan := worker.scanHandoffs(working, start, end, slices.Clone(working[start:end]))
	if scan.tailStart != end || len(scan.turns) == 0 {
		return
	}
	select {
	case c.slots <- struct{}{}:
	default:
		return
	}
	// The pass outlives the turn on the agent's context it is handed, and ends when the agent closes
	passCtx, cancel := context.WithCancel(ctx)
	token := &pass{window: window{session: c.session, start: start, end: end, identities: identities(working, end)}, cancel: cancel, done: make(chan struct{})}
	st.mu.Lock()
	if st.pending != nil || st.entry != nil {
		st.mu.Unlock()
		cancel()
		<-c.slots
		return
	}
	st.pending = token
	st.mu.Unlock()
	focus := deriveFocus(profileOf(env), working)
	turns := scan.turns
	// The pass tells nobody of itself: its headway and prompt reading reach only a compaction that waits on it
	passEnv := *env
	passEnv.Progress, passEnv.Reading, passEnv.Notify = token.touch, token.read, nil
	go c.run(passCtx, &passEnv, worker, turns, focus, token, origin)
}

func identities(messages []*sessionsv1.Message, end int) []identity {
	out := make([]identity, 0, end)
	for _, m := range messages[:end] {
		out = append(out, identityOf(m))
	}
	return out
}

// Copy of the summarising state that keeps nothing with the session, for a pass in the background
func (c *compressor) worker(env *contexts.Env) *compressor {
	worker := &compressor{s: c.s, session: c.session, route: c.route, window: c.window, reserve: c.reserve, threshold: c.threshold, tailBudget: c.tailBudget,
		maxSummary: c.maxSummary, previous: c.previous, hasUser: c.hasUser, fallenBack: c.fallenBack, lastAuxModel: c.lastAuxModel, env: env, slots: c.slots,
		limits: c.limits}
	held := counterHolder{counter: c.counter(), image: c.imageCost()}
	if env != nil && env.Tokens != nil {
		held.counter = env.Tokens
	}
	if env != nil && env.Image != nil {
		held.image = env.Image
	}
	worker.counting.Store(held)
	return worker
}

// Runs the summary of the pass and keeps it while the pass still holds the slot
func (c *compressor) run(ctx context.Context, env *contexts.Env, worker *compressor, turns []*sessionsv1.Message, focus string, token *pass, origin string) {
	st := c.prepared
	var entry *preparedSummary
	started := time.Now()
	defer func() {
		st.mu.Lock()
		if st.pending == token {
			st.pending = nil
			if entry != nil {
				st.entry = entry
			} else {
				st.retryAfter = time.Now().Add(c.bounds().backoff)
				if worker.cooldownUntil.After(st.retryAfter) {
					st.retryAfter = worker.cooldownUntil
				}
			}
		}
		st.mu.Unlock()
		close(token.done)
		<-c.slots
	}()
	log.Info().Msgf("prepared compaction: pass started session=%s origin=%s window=%d-%d turns=%d",
		token.session, origin, token.start, token.end, len(turns))
	// The copy is the pass's own, whose lock summarize lets go for each call of the summariser
	worker.mu.Lock()
	summary, err := worker.summarize(ctx, env, worker.attempt, turns, focus, "", false, pinned{}, false)
	worker.mu.Unlock()
	cancelled := func() {
		token.mu.Lock()
		reason := token.reason
		token.mu.Unlock()
		log.Info().Msgf("prepared compaction: pass cancelled session=%s after %.1fs (%s)",
			token.session, time.Since(started).Seconds(), reason)
	}
	switch {
	case ctx.Err() != nil:
		cancelled()
	case err != nil:
		log.Warn().Err(err).Msgf("prepared compaction: pass crashed session=%s", token.session)
	case summary != "":
		entry = &preparedSummary{window: token.window, summary: summary, body: worker.previous, model: worker.lastAuxModel,
			auxFailedModel: worker.auxFailedModel, auxFailure: worker.auxFailure, record: worker.record}
		log.Info().Msgf("prepared compaction: pass completed session=%s window=%d-%d in %.1fs", token.session, token.start, token.end,
			time.Since(started).Seconds())
	default:
		log.Warn().Msgf("prepared compaction: pass failed session=%s after %.1fs: %s", token.session, time.Since(started).Seconds(),
			cmp.Or(worker.lastError, "summariser returned nothing"))
	}
}

// Summary prepared for the window of the messages starting at start, waiting for a pass still running that covers it, its headway and
// prompt reading counted as the compaction's of the env. nil for a fresh compaction, one a memory provider adds context to, or none that
// fits. Called with the lock held, which a wait lets go
func (c *compressor) takePrepared(ctx context.Context, env *contexts.Env, messages []*sessionsv1.Message, start int, fresh, memory bool) *preparedSummary {
	st := c.prepared
	if st == nil {
		return nil
	}
	if memory {
		st.mu.Lock()
		first := !st.needsMemory
		st.needsMemory = true
		st.mu.Unlock()
		if first {
			log.Info().Msg("prepared compaction: off for this agent (memory provider supplies compaction context)")
		}
	}
	st.mu.Lock()
	entry, pending := st.entry, st.pending
	st.entry = nil
	boundaries := st.boundaries
	st.mu.Unlock()
	reason := ""
	if fresh || memory {
		reason = "fresh summary required"
	}
	if reason == "" && entry != nil {
		reason = entry.mismatch(messages, c.session, start)
	}
	if reason == "" || entry == nil {
		switch {
		case pending != nil && pending.mismatch(messages, c.session, start) == "" && reason == "" && entry == nil:
			entry, reason = c.await(ctx, env, pending)
			st.mu.Lock()
			crossed := st.boundaries != boundaries
			st.mu.Unlock()
			if entry == nil && crossed {
				reason = "running pass discarded"
			}
		case entry == nil && reason == "":
			reason = "no candidate"
			if pending != nil {
				reason = "running pass does not fit"
			}
		}
	}
	st.mu.Lock()
	if st.pending == pending {
		st.pending = nil
	}
	st.entry = nil
	st.mu.Unlock()
	if pending != nil {
		// Done already, or superseded by this compaction: nothing is paid for it any more
		why := "superseded"
		if reason == waitExpired || reason == waitCancelled {
			why = reason
		}
		pending.stop(why)
	}
	if reason != "" || entry == nil {
		if entry != nil || pending != nil {
			log.Info().Msgf("prepared compaction: splice miss session=%s reason=%s", c.session, cmp.Or(reason, "none"))
		}
		return nil
	}
	log.Info().Msgf("prepared compaction: splice hit session=%s window=%d-%d", c.session, entry.start, entry.end)
	return entry
}

// Why a compaction stopped waiting on a running pass, besides the pass ending
const (
	waitExpired   = "running pass did not finish in time"
	waitCancelled = "host cancelled the wait"
)

// Waits once for the running pass, its streaming counted as the progress of the compaction of the env and its prompt reading as that
// compaction's, until it ends, the compaction is given up, or the deadline passes: the host's own when its context has one, otherwise the
// summary task's time limit pushed back by each stretch the pass spends reading its prompt. Called with the lock held, which it lets go
// while it waits
func (c *compressor) await(ctx context.Context, env *contexts.Env, pending *pass) (*preparedSummary, string) {
	limit := c.bounds().pass
	if env != nil && env.Aux != nil {
		limit = cmp.Or(env.Aux.Timeout(Task), limit)
	}
	var expired <-chan time.Time
	var timer *time.Timer
	var moved sync.Mutex
	deadline := time.Now().Add(limit)
	if _, hosted := ctx.Deadline(); !hosted {
		timer = time.NewTimer(limit)
		defer timer.Stop()
		expired = timer.C
	}
	pending.mu.Lock()
	pending.progress = func() {
		if env != nil && env.Progress != nil {
			env.Progress()
		}
	}
	pending.reading = func(spent time.Duration) {
		if timer != nil && spent > 0 {
			moved.Lock()
			deadline = deadline.Add(spent)
			timer.Reset(time.Until(deadline))
			moved.Unlock()
		}
		if env != nil && env.Reading != nil {
			env.Reading(spent)
		}
	}
	pending.mu.Unlock()
	defer func() {
		pending.mu.Lock()
		pending.progress, pending.reading = nil, nil
		pending.mu.Unlock()
	}()
	log.Info().Msgf("prepared compaction: waiting for the running pass session=%s window=%d-%d",
		pending.session, pending.start, pending.end)
	c.mu.Unlock()
	defer c.mu.Lock()
	select {
	case <-pending.done:
	case <-expired:
		return nil, waitExpired
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, waitExpired
		}
		return nil, waitCancelled
	}
	st := c.prepared
	st.mu.Lock()
	entry := st.entry
	st.entry = nil
	st.mu.Unlock()
	if entry == nil || !slices.Equal(entry.identities, pending.identities) {
		return nil, "running pass failed"
	}
	return entry, ""
}

// Leaves the compressor as an inline summary would have: the prepared summary the base of the next one, the main model that stood in for
// the summarising model told as the inline summary tells it, and the figures of its calls in the record
func (c *compressor) adopt(prepared *preparedSummary) {
	c.succeeded(prepared.body)
	c.lastAuxModel = cmp.Or(prepared.model, c.lastAuxModel)
	c.auxFailedModel, c.auxFailure = prepared.auxFailedModel, prepared.auxFailure
	r := prepared.record
	c.record.AuxModel, c.record.AuxProvider = cmp.Or(r.AuxModel, c.record.AuxModel), cmp.Or(r.AuxProvider, c.record.AuxProvider)
	c.record.AuxPrompt, c.record.AuxReserve, c.record.AuxWindow, c.record.FitMargin = r.AuxPrompt, r.AuxReserve, r.AuxWindow, r.FitMargin
	c.record.AuxCall, c.record.PromptBuild, c.record.FirstProgress, c.record.Generation = r.AuxCall, r.PromptBuild, r.FirstProgress, r.Generation
	c.record.Input, c.record.Sampled, c.record.Omitted = r.Input, r.Sampled, r.Omitted
	c.record.Records, c.record.SampledRecords, c.record.Elided = r.Records, r.SampledRecords, r.Elided
	c.record.Fallback = c.record.Fallback || r.Fallback
	c.record.Focus = c.record.Focus || r.Focus
	if r.Failure != "" {
		c.record.Failure = cmp.Or(c.record.Failure, r.Failure)
	}
	c.record.Prepared = true
}
