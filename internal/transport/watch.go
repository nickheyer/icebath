package transport

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// How often a silent stream gets a liveness line, and how often the watch looks at it
	heartbeat = 30 * time.Second
	poll      = 300 * time.Millisecond
	// Silence after which the user is shown what the stream waits on
	waitShown = 60 * time.Second
	// Time before a watchdog fires inside which the notice says still waiting
	nearDeadline = 15 * time.Second
	// Silence of an interrupted wait for a first answer that counts as a stall
	InterruptedStall = 30 * time.Second
)

// Watch over one streamed request: it drops the request when it stays silent past its stale limit, its connection stays quiet past its
// read limit or it streams past its lifetime, and tells the user how the wait goes
type Watch struct {
	Timeouts Timeouts
	// Model asked, for the lines shown, and rough tokens of the request's context
	Model  string
	Tokens int
	// Where the lines shown go
	Emit provider.StreamFunc
	// Known is the model of the request, told the pace of a reply that ends well and the silence a cut one reached, so the next request
	// waits as long as the model takes. nil tells nothing
	Known *Model

	mu      sync.Mutex
	started time.Time
	kill    string
	after   float64
	cancel  context.CancelFunc
	// Events of the reply the watch saw since the request went out
	events int
	// Time the server spent reading the prompt, which the stream's lifetime leaves out
	reading time.Duration
	// Hands the consumer one event at a time, from the watch's own goroutines and the call Await runs alike. over is set once Await
	// returned, so the call it gave up on tells nothing after it
	telling sync.Mutex
	over    bool
}

// Words a request the provider took and never answered adds to the words of its cut
const SilentHint = "The provider took the request but sent no answer and no error, which some providers do when they quietly refuse a " +
	"model for the account. Pick another model with /model, or add a fallback model."

// unheard returns the text with SilentHint after it when the provider sent no event of the reply.
func unheard(text string, unanswered bool) string {
	if unanswered {
		return text + " " + SilentHint
	}
	return text
}

// Request cut for staying silent past its stale limit, which is worth asking again
type StallError struct {
	Silence time.Duration
	Model   string
	// Limit of a request that wasn't streamed, 0 for a stream
	Limit time.Duration
	// No event of the reply came after the provider took the request
	Unanswered bool
	// Setting to raise for more time, with where it is, when it isn't the request kind's own limit under Connections
	Setting string
}

func (e *StallError) Error() string {
	if e.Limit == 0 {
		return unheard(fmt.Sprintf("%s sent nothing for %s, so icebath closed the connection. Raise %s to allow more time.",
			cmp.Or(e.Model, "The model"), strs.Span(seconds(e.Silence)), cmp.Or(e.Setting, "Stream idle timeout under Connections")), e.Unanswered)
	}
	setting := cmp.Or(e.Setting, "Response timeout under Connections")
	if !e.Unanswered {
		return fmt.Sprintf("The provider was still answering after %s, past the %s limit for a whole reply, so the request was stopped. Raise "+
			"%s to allow more time.", strs.Span(seconds(e.Silence)), strs.Span(seconds(e.Limit)), setting)
	}
	return unheard(fmt.Sprintf("The provider sent nothing for %s, past the %s silence limit, so the request was stopped. Raise %s to allow more "+
		"time.", strs.Span(seconds(e.Silence)), strs.Span(seconds(e.Limit)), setting), true)
}

func (e *StallError) Timeout() bool { return true }

// Request a wire's own watch cut, told in the wire's words, which name the setting that governs the cut
type CutError struct {
	Text string
	// No event of the reply came after the provider took the request
	Unanswered bool
}

func (e *CutError) Error() string { return unheard(e.Text, e.Unanswered) }

func (e *CutError) Timeout() bool { return true }

// Reply cut for streaming past transports.stream_max_lifetime
type LifetimeError struct {
	Elapsed time.Duration
	Cap     time.Duration
}

func (e *LifetimeError) Error() string {
	return fmt.Sprintf("The reply was still coming after %s, past the %s stream duration limit, so it was cut. Raise Stream duration under "+
		"Connections to give this model longer.", strs.Span(seconds(e.Elapsed)), strs.Span(seconds(e.Cap)))
}

func (e *LifetimeError) Timeout() bool { return true }

// Stream whose connection stayed quiet past its read limit
type QuietError struct {
	After time.Duration
}

func (e *QuietError) Error() string {
	return fmt.Sprintf("The provider's reply sent nothing for %s, so reading it stopped.", strs.Span(seconds(e.After)))
}

func (e *QuietError) Timeout() bool { return true }

// Interrupted request that had waited long on a first answer, which counts toward the session's stalls
type WaitedError struct {
	Waited time.Duration
	Err    error
}

func (e *WaitedError) Error() string { return e.Err.Error() }

func (e *WaitedError) Unwrap() error { return e.Err }

// Tell hands an event of the request to the consumer, one at a time with the lines the watch shows, and drops an event a call that Await
// gave up on tells after Await returned. A call Await runs tells its events through it
func (w *Watch) Tell(event provider.StreamEvent) error {
	w.telling.Lock()
	defer w.telling.Unlock()
	if w.Emit == nil || w.over {
		return nil
	}
	return w.Emit(event)
}

func (w *Watch) emit(kind provider.EventKind, text string) {
	_ = w.Tell(provider.StreamEvent{Kind: kind, Text: text})
}

// model returns the model's name for the middle of a sentence.
func (w *Watch) model() string {
	return cmp.Or(w.Model, "the model")
}

// subject returns the model's name for the start of a sentence.
func (w *Watch) subject() string {
	return cmp.Or(w.Model, "The model")
}

// Records the kill that cuts the attempt, the first one winning unless a lifetime cut comes after
func (w *Watch) fire(reason string, elapsed float64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.kill == "" || reason == "lifetime" {
		w.kill, w.after = reason, elapsed
	}
	if w.cancel != nil {
		w.cancel()
	}
}

func (w *Watch) killed() (string, float64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.kill, w.after
}

// heard counts an event of the reply.
func (w *Watch) heard() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.events++
}

// unanswered reports whether no event of the reply reached the watch since the request went out.
func (w *Watch) unanswered() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.events == 0
}

// Read credits d of prompt reading to the stream and pushes its lifetime limit back by as much: the limit is for a reply that keeps
// streaming, not for a server reading a long prompt
func (w *Watch) Read(d time.Duration) {
	if d <= 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reading = extendedBy(w.reading, d)
}

// credited returns the prompt reading credited to the stream since the request went out.
func (w *Watch) credited() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reading
}

// extendedBy returns a limit raised by more, Forever for one too long to hold.
func extendedBy(limit, more time.Duration) time.Duration {
	if more > 0 && limit > Forever-more {
		return Forever
	}
	return limit + more
}

// firstWait returns the longest wait for the first event of the reply: the stale limit, raised to the first event wait when that is longer.
func (t Timeouts) firstWait() time.Duration {
	if t.Stale == Forever || t.First <= t.Stale {
		return t.Stale
	}
	return t.First
}

// observe tells the model of the request the pace of its reply, nothing for a watch of no model.
func (w *Watch) observe(first, silence time.Duration) {
	if w.Known != nil {
		w.Known.Observe(first, silence)
	}
}

// Arms the watch over the wait for the answer's headers, which the cancel cuts: the wait for a first event counted from the attempt's start
// and the read limit. The stop it gives ends the wait
func (w *Watch) Headers(cancel context.CancelFunc) func() {
	w.mu.Lock()
	w.started, w.cancel, w.events, w.reading = time.Now(), cancel, 0, 0
	w.mu.Unlock()
	first := w.Timeouts.firstWait()
	log.Debug().Msgf("stream watchdog armed: stale=%s first=%s cap=%s model=%s", window(w.Timeouts.Stale), window(first),
		window(w.Timeouts.Lifetime), w.model())
	read := time.AfterFunc(w.Timeouts.Read, func() { w.fire("read", w.Timeouts.Read.Seconds()) })
	stale := func() {}
	if first > 0 && first != Forever {
		// The cut of a silent wait runs on the timer's goroutine, so the end of the wait waits for a cut under way and nothing of the
		// cut reaches the consumer after the wait ended
		var guard sync.Mutex
		armed := true
		timer := time.AfterFunc(first, func() {
			guard.Lock()
			defer guard.Unlock()
			if !armed {
				return
			}
			w.mu.Lock()
			started := w.started
			w.mu.Unlock()
			elapsed := time.Since(started)
			w.stalled(elapsed)
			w.observe(elapsed, 0)
			w.fire("stale", elapsed.Seconds())
		})
		stale = func() {
			guard.Lock()
			armed = false
			guard.Unlock()
			timer.Stop()
		}
	}
	return func() {
		read.Stop()
		stale()
	}
}

// Seconds of a watchdog window for the log, no limit said in words
func window(d time.Duration) string {
	if d == Forever || d == 0 {
		return "inf"
	}
	return strconv.FormatFloat(d.Seconds(), 'f', 0, 64)
}

// Lines shown once a stream is dropped for its silence
func (w *Watch) stalled(silence time.Duration) {
	unanswered := w.unanswered()
	received := "no chunks received"
	if !unanswered {
		received = "no chunks since the last one"
	}
	log.Warn().Msgf("Stream stale for %.0fs (threshold %.0fs), %s. model=%s context=~%s tokens. Killing connection.",
		silence.Seconds(), w.Timeouts.Stale.Seconds(), received, w.model(), strs.Thousands(w.Tokens))
	w.emit(provider.EventStatus, unheard(fmt.Sprintf("%s sent nothing for %s, with about %s tokens of session to read. Connecting again.",
		w.subject(), strs.Span(seconds(silence)), strs.Thousands(w.Tokens)), unanswered))
	w.emit(provider.EventWait, fmt.Sprintf("Nothing from the provider for %s. Connecting again.", strs.Span(seconds(silence))))
	w.emit(provider.EventActivity, fmt.Sprintf("connecting again after %s of silence", strs.Span(seconds(silence))))
}

// Error of an attempt cut by the watch, the cause of one it didn't cut. The context's own when the caller cancelled
func (w *Watch) Failed(ctx context.Context, cause error) error {
	reason, elapsed := w.killed()
	switch reason {
	case "stale":
		return &TimeoutError{Phase: PhaseRead, Err: &StallError{Silence: Seconds(elapsed), Model: w.Model, Unanswered: w.unanswered(),
			Setting: w.Timeouts.Setting}}
	case "lifetime":
		return &TimeoutError{Phase: PhaseRead, Err: &LifetimeError{Elapsed: Seconds(elapsed), Cap: w.Timeouts.Lifetime}}
	case "read":
		return &TimeoutError{Phase: PhaseRead, Err: &QuietError{After: Seconds(elapsed)}}
	}
	if ctx.Err() != nil {
		// Only a wait the reply never began counts: an interrupt in the middle of a reply stays neutral
		if silence := time.Since(w.started); w.unanswered() && silence >= InterruptedStall && silence <= w.Timeouts.Stale {
			log.Warn().Msgf("Interrupted provider wait counted as stale after %.0fs with no output.", silence.Seconds())
			return &WaitedError{Waited: silence, Err: ctx.Err()}
		}
		return ctx.Err()
	}
	return Timed(cause, PhaseRead)
}

// Reads a stream's frames under the watch, handing each to handle until it ends the stream or the stream ends. Handle says whether the
// frame was output, which restarts the silence clock, and whether reading stops there. The read and the context are cut by the cancel the
// watch's header wait was given
func (w *Watch) Run(ctx context.Context, next func() (*Frame, error), handle func(*Frame) (live, stop bool, err error)) error {
	type read struct {
		frame *Frame
		err   error
	}
	frames := make(chan read, 32)
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			frame, err := next()
			select {
			case frames <- read{frame, err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	firstWait := w.Timeouts.firstWait()
	stale := time.NewTimer(firstWait)
	defer stale.Stop()
	readTimer := time.NewTimer(w.Timeouts.Read)
	defer readTimer.Stop()
	w.mu.Lock()
	started := w.started
	w.mu.Unlock()
	if started.IsZero() {
		started = time.Now()
	}
	var life <-chan time.Time
	var lifeTimer *time.Timer
	if w.Timeouts.Lifetime > 0 {
		lifeTimer = time.NewTimer(extendedBy(w.Timeouts.Lifetime, w.credited()) - time.Since(started))
		defer lifeTimer.Stop()
		life = lifeTimer.C
	}
	stale.Reset(firstWait - time.Since(started))
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	last, beat, first := started, time.Now(), time.Time{}
	// Longest silence between two events of the reply, which a reply that ends well tells the model's pace with
	var gap time.Duration
	paced := func() {
		if !first.IsZero() {
			w.observe(first.Sub(started), gap)
		}
	}
	var notice wait
	noticeAt := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return w.Failed(ctx, ctx.Err())
		case now := <-ticker.C:
			if !noticeAt.IsZero() && last.After(noticeAt) {
				w.emit(provider.EventWait, "")
				noticeAt, notice = time.Time{}, wait{}
			}
			if now.Sub(beat) < heartbeat {
				continue
			}
			beat = now
			silence := now.Sub(last)
			if silence < waitShown {
				w.emit(provider.EventActivity, fmt.Sprintf("waiting for the reply, nothing yet after %s", strs.Span(seconds(silence))))
				continue
			}
			phase := "first_chunk"
			if !first.IsZero() {
				phase = "post_chunk"
			}
			var deadline *Deadline
			if limit := w.Timeouts.Stale; limit != Forever {
				if first.IsZero() {
					limit = firstWait
				}
				deadline = &Deadline{Label: "stream stale", Remaining: limit - silence}
			}
			if !notice.emits(phase, deadline) {
				w.emit(provider.EventActivity, "waiting for the reply, "+fmt.Sprintf(waitPhases[phase], strs.Span(seconds(silence))))
				continue
			}
			noticeAt = beat
			w.emit(provider.EventWait, WaitText(w.model(), silence, phase, deadline))
		case <-stale.C:
			silence := time.Since(last)
			w.stalled(silence)
			if first.IsZero() {
				w.observe(silence, 0)
			} else {
				w.observe(0, silence)
			}
			w.fire("stale", silence.Seconds())
			return w.Failed(ctx, nil)
		case <-readTimer.C:
			w.fire("read", w.Timeouts.Read.Seconds())
			return w.Failed(ctx, nil)
		case now := <-life:
			reading := w.credited()
			if remaining := extendedBy(w.Timeouts.Lifetime, reading) - now.Sub(started); remaining > 0 {
				lifeTimer.Reset(remaining)
				continue
			}
			if now.Sub(last) >= w.Timeouts.Stale && (!first.IsZero() || now.Sub(last) >= firstWait) {
				w.stalled(now.Sub(last))
				w.fire("stale", now.Sub(last).Seconds())
				return w.Failed(ctx, nil)
			}
			elapsed := now.Sub(started)
			log.Warn().Msgf("Stream still running after %.0fs (stream_max_lifetime %.0fs, %.0fs of prompt reading left out), killing "+
				"connection. model=%s", elapsed.Seconds(), w.Timeouts.Lifetime.Seconds(), reading.Seconds(), w.model())
			w.emit(provider.EventStatus, fmt.Sprintf("⚠ The reply from %s was still coming after %s, past the %s stream duration limit, so it is cut.",
				w.model(), strs.Span(seconds(elapsed)), strs.Span(seconds(w.Timeouts.Lifetime))))
			w.fire("lifetime", elapsed.Seconds())
			return w.Failed(ctx, nil)
		case r := <-frames:
			if r.err != nil {
				if errors.Is(r.err, io.EOF) {
					paced()
					return nil
				}
				return w.Failed(ctx, r.err)
			}
			reset(readTimer, w.Timeouts.Read)
			live, stop, err := handle(r.frame)
			if live {
				w.heard()
				now := time.Now()
				if first.IsZero() {
					first = now
				} else {
					gap = max(gap, now.Sub(last))
				}
				last = now
				reset(stale, w.Timeouts.Stale)
			}
			if err != nil || stop {
				w.fire("", 0)
				if err == nil {
					paced()
				}
				return err
			}
		}
	}
}

func reset(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

// Watchdog that would drop a silent request and the time until it fires
type Deadline struct {
	Label     string
	Remaining time.Duration
}

// What the user was last shown of a wait: its phase, the watchdog it named, and whether it said it was near
type wait struct {
	phase, label string
	labelled     bool
	near         bool
}

// Whether the wait gets a new notice: the first of a silence, one whose phase or watchdog changed, and once near the deadline
func (n *wait) emits(phase string, deadline *Deadline) bool {
	label, labelled := "", deadline != nil
	if labelled {
		label = deadline.Label
	}
	near := deadline != nil && deadline.Remaining <= nearDeadline
	emit := n.phase != phase || n.labelled != labelled || n.label != label || near && !n.near
	n.phase, n.label, n.labelled = phase, label, labelled
	if near {
		n.near = true
	}
	return emit
}

var waitPhases = map[string]string{
	"first_event":  "%s with no answer yet",
	"reconnect":    "%s with no answer since connecting again",
	"pre_progress": "%s with the reply open but no progress",
	"post_event":   "%s with the reply open but quiet",
	"first_chunk":  "%s with no text yet",
	"post_chunk":   "%s since its last text",
}

// Line naming what a silent request waits on and the watchdog that would drop it
func WaitText(model string, silence time.Duration, phase string, deadline *Deadline) string {
	lead := "Waiting for"
	if deadline != nil && deadline.Remaining <= nearDeadline {
		lead = "Still waiting for"
	}
	text := fmt.Sprintf("%s %s, ", lead, model) + fmt.Sprintf(waitPhases[phase], strs.Span(seconds(silence))) + "."
	if deadline != nil {
		text += fmt.Sprintf(" icebath connects again in %s.", strs.Span(seconds(max(0, deadline.Remaining))))
	}
	return text
}

// Waits on a request that isn't streamed: shows what it waits on while it is silent and drops it once silent past its stale limit, the
// call given the context the drop cancels
func Await[T any](ctx context.Context, w *Watch, call func(context.Context) (T, error)) (T, error) {
	var zero T
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	w.mu.Lock()
	w.started, w.cancel, w.events = time.Now(), cancel, 0
	w.mu.Unlock()
	w.telling.Lock()
	w.over = false
	w.telling.Unlock()
	defer func() {
		w.telling.Lock()
		w.over = true
		w.telling.Unlock()
	}()
	w.emit(provider.EventActivity, "waiting for the provider to answer")
	go func() {
		value, err := call(ctx)
		done <- result{value, err}
	}()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	var notice wait
	polls := 0
	for {
		select {
		case r := <-done:
			waited := time.Since(w.started)
			switch {
			case r.err == nil:
				w.observe(waited, 0)
			case parent.Err() != nil && waited >= InterruptedStall:
				log.Warn().Msgf("Interrupted provider wait counted as stale after %.0fs with no output.", waited.Seconds())
				return r.value, &WaitedError{Waited: waited, Err: parent.Err()}
			}
			return r.value, r.err
		case now := <-ticker.C:
			silence := now.Sub(w.started)
			if polls++; polls%100 == 0 {
				var deadline *Deadline
				if w.Timeouts.Stale != Forever {
					deadline = &Deadline{Label: "wall-clock stale", Remaining: w.Timeouts.Stale - silence}
				}
				switch {
				case silence < waitShown:
					w.emit(provider.EventActivity, "waiting for the provider to answer")
				case notice.emits("first_event", deadline):
					w.emit(provider.EventWait, WaitText(w.model(), silence, "first_event", deadline))
				default:
					w.emit(provider.EventActivity, fmt.Sprintf("waiting for the provider to answer, nothing yet after %s", strs.Span(seconds(silence))))
				}
			}
			if w.Timeouts.Stale == Forever || silence <= w.Timeouts.Stale {
				continue
			}
			log.Warn().Msgf("Non-streaming API call stale for %.0fs (threshold %.0fs). model=%s context=~%s tokens. Killing connection.",
				silence.Seconds(), w.Timeouts.Stale.Seconds(), w.model(), strs.Thousands(w.Tokens))
			w.observe(silence, 0)
			w.emit(provider.EventStatus, unheard(fmt.Sprintf("%s sent nothing for %s, so the request is stopped.", w.subject(),
				strs.Span(seconds(silence))), true))
			w.emit(provider.EventActivity, fmt.Sprintf("stopped a request silent for %s", strs.Span(seconds(silence))))
			cancel()
			select {
			case r := <-done:
				if r.err == nil || !errors.Is(r.err, context.Canceled) {
					return r.value, r.err
				}
			case <-time.After(2 * time.Second):
			}
			return zero, &TimeoutError{Phase: PhaseRead, Err: &StallError{Silence: silence, Model: w.Model, Limit: w.Timeouts.Stale, Unanswered: true,
				Setting: w.Timeouts.Setting}}
		}
	}
}

// Length of time rounded to whole seconds, at least one, as a user reads a wait
func seconds(d time.Duration) time.Duration {
	return max(d.Round(time.Second), time.Second)
}
