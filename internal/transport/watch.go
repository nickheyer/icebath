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

	"github.com/lotekrelay/icebath/v2/internal/provider"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Heartbeat notice interval and watchdog polling cadence.
	heartbeat = 30 * time.Second
	poll      = 300 * time.Millisecond
	// Idle threshold before emitting wait status notices.
	waitShown = 60 * time.Second
	// Remaining deadline window that switches notices to "Still waiting".
	nearDeadline = 15 * time.Second
	// Minimum silence duration before an interrupted initial wait counts as a stall.
	InterruptedStall = 30 * time.Second
)

// Watch supervises a single request against idle, read, and lifetime timeouts while emitting progress notices.
type Watch struct {
	Timeouts Timeouts
	// Model name for status messages and estimated context token count.
	Model  string
	Tokens int
	// Stream callback for status and wait notices.
	Emit provider.StreamFunc
	// Optional model tracker updated with observed first-event and inter-event latencies.
	Known *Model

	mu      sync.Mutex
	started time.Time
	kill    string
	after   float64
	cancel  context.CancelFunc
	// Count of live stream events received since the request started.
	events int
	// Server prompt-reading time credited against the stream lifetime limit.
	reading time.Duration
	// Serializes consumer emissions across Watch goroutines and Await calls (over suppresses late emissions after Await returns).
	telling sync.Mutex
	over    bool
}

// SilentHint explains why a provider may accept a request and return neither output nor an error.
const SilentHint = "The provider accepted the request but returned no output or error, which often happens when access to the model is " +
	"restricted for this account. Pick another model with /model or configure a fallback model."

// unheard appends SilentHint when the provider emitted no response events before failing.
func unheard(text string, unanswered bool) string {
	if unanswered {
		return text + " " + SilentHint
	}
	return text
}

// StallError indicates a request was aborted after exceeding its idle or non-streaming response timeout.
type StallError struct {
	Silence time.Duration
	Model   string
	// Non-streaming timeout limit, or 0 for streaming idle timeouts.
	Limit time.Duration
	// True if no response events were received before the timeout.
	Unanswered bool
	// Where the active timeout is set, in words for a person, or empty for the shared transports settings.
	Setting string
}

func (e *StallError) Error() string {
	if e.Limit == 0 {
		return unheard(fmt.Sprintf("%s produced no output for %s, so icebath closed the connection. Raise %s to allow more time.",
			cmp.Or(e.Model, "The model"), strs.Span(seconds(e.Silence)), cmp.Or(e.Setting, transportconfig.StreamStaleTimeout+" in /settings")),
			e.Unanswered)
	}
	setting := cmp.Or(e.Setting, transportconfig.CallStaleTimeout+" in /settings")
	if !e.Unanswered {
		return fmt.Sprintf("The provider was still generating after %s, exceeding the %s response limit, and the request stopped. Raise "+
			"%s to allow more time.", strs.Span(seconds(e.Silence)), strs.Span(seconds(e.Limit)), setting)
	}
	return unheard(fmt.Sprintf("The provider produced no output for %s, exceeding the %s idle limit, and the request stopped. Raise %s to allow more "+
		"time.", strs.Span(seconds(e.Silence)), strs.Span(seconds(e.Limit)), setting), true)
}

func (e *StallError) Timeout() bool { return true }

// CutError wraps a transport-specific watchdog message with optional silent-acceptance context.
type CutError struct {
	Text string
	// True if no response events were received before the cut.
	Unanswered bool
}

func (e *CutError) Error() string { return unheard(e.Text, e.Unanswered) }

func (e *CutError) Timeout() bool { return true }

// LifetimeError indicates a stream exceeded transports.stream_max_lifetime.
type LifetimeError struct {
	Elapsed time.Duration
	Cap     time.Duration
}

func (e *LifetimeError) Error() string {
	return fmt.Sprintf("Response continued past %s, exceeding the %s stream duration limit, so the stream was cut. Raise Stream duration under "+
		"Connections to allow longer runs.", strs.Span(seconds(e.Elapsed)), strs.Span(seconds(e.Cap)))
}

func (e *LifetimeError) Timeout() bool { return true }

// QuietError indicates a stream socket produced no data within its read timeout.
type QuietError struct {
	After time.Duration
}

func (e *QuietError) Error() string {
	return fmt.Sprintf("No stream data received for %s, so reading stopped.", strs.Span(seconds(e.After)))
}

func (e *QuietError) Timeout() bool { return true }

// WaitedError wraps a cancelled request that waited past InterruptedStall without output.
type WaitedError struct {
	Waited time.Duration
	Err    error
}

func (e *WaitedError) Error() string { return e.Err.Error() }

func (e *WaitedError) Unwrap() error { return e.Err }

// Tell emits a stream event serially, ignoring late calls after Await finishes.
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

// fire records the watchdog trigger reason (preferring the first trigger unless overridden by lifetime) and cancels the request.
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

// heard records receipt of a response event.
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

// Read credits server prompt-reading duration d so prefill time does not count against stream lifetime.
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

// extendedBy returns limit raised by more, or Forever if the sum overflows.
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

// observe records response latency metrics on w.Known if present.
func (w *Watch) observe(first, silence time.Duration) {
	if w.Known != nil {
		w.Known.Observe(first, silence)
	}
}

// Headers arms first-event stale and socket-read watchdogs until the returned stop function is called.
func (w *Watch) Headers(cancel context.CancelFunc) func() {
	w.mu.Lock()
	w.started, w.cancel, w.events, w.reading = time.Now(), cancel, 0, 0
	w.mu.Unlock()
	first := w.Timeouts.firstWait()
	log.Debug().Msgf("stream watchdog armed: stale=%s first=%s cap=%s model=%s", window(w.Timeouts.Stale), window(first),
		window(w.Timeouts.Lifetime), w.model())
	readStop := func() {}
	if w.Timeouts.Read > 0 && w.Timeouts.Read < Forever {
		read := time.AfterFunc(w.Timeouts.Read, func() {
			defer Recovered("cutting a provider request that sent nothing")
			w.fire("read", w.Timeouts.Read.Seconds())
		})
		readStop = func() { read.Stop() }
	}
	stale := func() {}
	if first > 0 && first != Forever {
		// Synchronize timer callbacks with stop() so stale notices cannot fire after headers arrive.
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
			// The request is cut even when telling the consumer about the silence panics.
			defer w.fire("stale", elapsed.Seconds())
			defer Recovered("telling the consumer the provider is silent")
			w.stalled(elapsed)
			w.observe(elapsed, 0)
		})
		stale = func() {
			guard.Lock()
			armed = false
			guard.Unlock()
			timer.Stop()
		}
	}
	return func() {
		readStop()
		stale()
	}
}

// window formats a watchdog duration in seconds (or "inf" when unbounded) for debug logging.
func window(d time.Duration) string {
	if d == Forever || d == 0 {
		return "inf"
	}
	return strconv.FormatFloat(d.Seconds(), 'f', 0, 64)
}

// stalled logs and emits status notices when a stream times out due to idle silence.
func (w *Watch) stalled(silence time.Duration) {
	unanswered := w.unanswered()
	received := "no chunks received"
	if !unanswered {
		received = "no chunks since the last one"
	}
	log.Warn().Msgf("Stream idle for %.0fs (threshold %.0fs), %s. model=%s context=~%s tokens. Closing connection.",
		silence.Seconds(), w.Timeouts.Stale.Seconds(), received, w.model(), strs.Thousands(w.Tokens))
	w.emit(provider.EventStatus, unheard(fmt.Sprintf("%s produced no output for %s (about %s context tokens). Reconnecting.",
		w.subject(), strs.Span(seconds(silence)), strs.Thousands(w.Tokens)), unanswered))
	w.emit(provider.EventWait, fmt.Sprintf("No response from provider for %s, reconnecting.", strs.Span(seconds(silence))))
	w.emit(provider.EventActivity, fmt.Sprintf("reconnecting after %s of silence", strs.Span(seconds(silence))))
}

// Failed maps watchdog triggers or context cancellations into TimeoutError, WaitedError, or Timed(cause).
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
		// Only count cancellations before any output arrives (mid-stream cancellations remain neutral).
		if silence := time.Since(w.started); w.unanswered() && silence >= InterruptedStall && silence <= w.Timeouts.Stale {
			log.Warn().Msgf("Interrupted provider wait counted as stale after %.0fs with no output.", silence.Seconds())
			return &WaitedError{Waited: silence, Err: ctx.Err()}
		}
		return ctx.Err()
	}
	return Timed(cause, PhaseRead)
}

// Run reads frames from next under idle, read, and lifetime watchdogs and passes each to handle until completion or error.
func (w *Watch) Run(ctx context.Context, next func() (*Frame, error), handle func(*Frame) (live, stop bool, err error)) error {
	type read struct {
		frame *Frame
		err   error
	}
	frames := make(chan read, 32)
	done := make(chan struct{})
	defer close(done)
	go func() {
		// A panic in the provider's frame decoder ends this request with a *CrashError the turn reports, not the process.
		defer func() {
			if p := recover(); p != nil {
				select {
				case frames <- read{err: Crashed("reading the provider's reply", p)}:
				case <-done:
				}
			}
		}()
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
	w.mu.Lock()
	started := w.started
	w.mu.Unlock()
	if started.IsZero() {
		started = time.Now()
	}
	var staleCh <-chan time.Time
	var stale *time.Timer
	if firstWait > 0 && firstWait < Forever {
		stale = time.NewTimer(max(firstWait-time.Since(started), time.Nanosecond))
		defer stale.Stop()
		staleCh = stale.C
	}
	var readCh <-chan time.Time
	var readTimer *time.Timer
	if w.Timeouts.Read > 0 && w.Timeouts.Read < Forever {
		readTimer = time.NewTimer(w.Timeouts.Read)
		defer readTimer.Stop()
		readCh = readTimer.C
	}
	var life <-chan time.Time
	var lifeTimer *time.Timer
	if w.Timeouts.Lifetime > 0 {
		lifeTimer = time.NewTimer(extendedBy(w.Timeouts.Lifetime, w.credited()) - time.Since(started))
		defer lifeTimer.Stop()
		life = lifeTimer.C
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	last, beat, first := started, time.Now(), time.Time{}
	// Longest inter-event silence observed, reported on clean completion.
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
				w.emit(provider.EventActivity, fmt.Sprintf("waiting for response (%s elapsed)", strs.Span(seconds(silence))))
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
				w.emit(provider.EventActivity, "waiting for response, "+fmt.Sprintf(waitPhases()[phase], strs.Span(seconds(silence))))
				continue
			}
			noticeAt = beat
			w.emit(provider.EventWait, WaitText(w.model(), silence, phase, deadline))
		case <-staleCh:
			silence := time.Since(last)
			w.stalled(silence)
			if first.IsZero() {
				w.observe(silence, 0)
			} else {
				w.observe(0, silence)
			}
			w.fire("stale", silence.Seconds())
			return w.Failed(ctx, nil)
		case <-readCh:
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
			log.Warn().Msgf("Stream exceeded max lifetime after %.0fs (limit %.0fs, excluded %.0fs prompt reading), closing connection. model=%s",
				elapsed.Seconds(), w.Timeouts.Lifetime.Seconds(), reading.Seconds(), w.model())
			w.emit(provider.EventStatus, fmt.Sprintf("⚠ Response from %s exceeded the %s stream duration limit after %s, so the stream was cut.",
				w.model(), strs.Span(seconds(w.Timeouts.Lifetime)), strs.Span(seconds(elapsed))))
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
				if stale != nil {
					if w.Timeouts.Stale > 0 && w.Timeouts.Stale < Forever {
						reset(stale, w.Timeouts.Stale)
					} else {
						stale.Stop()
						staleCh = nil
					}
				}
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
	if t == nil || d <= 0 || d >= Forever {
		return
	}
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

// Deadline pairs a watchdog label with the remaining time until it fires.
type Deadline struct {
	Label     string
	Remaining time.Duration
}

// wait tracks the last emitted wait notice state to suppress duplicate notices.
type wait struct {
	phase, label string
	labelled     bool
	near         bool
}

// emits reports whether a new wait notice should be emitted for phase and deadline.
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

// waitPhases words each watchdog wait phase around the formatted silence duration.
var waitPhases = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"first_event":  "%s with no response yet",
		"reconnect":    "%s with no response since reconnecting",
		"pre_progress": "%s with stream open but no progress",
		"post_event":   "%s with stream open but idle",
		"first_chunk":  "%s with no output yet",
		"post_chunk":   "%s since last output",
	}
})

// WaitText formats a status line describing the current wait phase and upcoming watchdog deadline.
func WaitText(model string, silence time.Duration, phase string, deadline *Deadline) string {
	lead := "Waiting for"
	if deadline != nil && deadline.Remaining <= nearDeadline {
		lead = "Still waiting for"
	}
	text := fmt.Sprintf("%s %s, ", lead, model) + fmt.Sprintf(waitPhases()[phase], strs.Span(seconds(silence))) + "."
	if deadline != nil {
		text += fmt.Sprintf(" Reconnecting in %s.", strs.Span(seconds(max(0, deadline.Remaining))))
	}
	return text
}

// Await supervises a non-streaming call with periodic wait notices and cancels it if silence exceeds Timeouts.Stale.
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
	w.emit(provider.EventActivity, "waiting for provider response")
	go func() {
		// A panic in the provider call ends this request with a *CrashError the turn reports, not the process.
		defer func() {
			if p := recover(); p != nil {
				done <- result{err: Crashed("waiting for the provider's reply", p)}
			}
		}()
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
					w.emit(provider.EventActivity, "waiting for provider response")
				case notice.emits("first_event", deadline):
					w.emit(provider.EventWait, WaitText(w.model(), silence, "first_event", deadline))
				default:
					w.emit(provider.EventActivity, fmt.Sprintf("waiting for provider response (%s elapsed)", strs.Span(seconds(silence))))
				}
			}
			if w.Timeouts.Stale == Forever || silence <= w.Timeouts.Stale {
				continue
			}
			log.Warn().Msgf("Non-streaming API call stale for %.0fs (threshold %.0fs). model=%s context=~%s tokens. Killing connection.",
				silence.Seconds(), w.Timeouts.Stale.Seconds(), w.model(), strs.Thousands(w.Tokens))
			w.observe(silence, 0)
			w.emit(provider.EventStatus, unheard(fmt.Sprintf("%s produced no output for %s, so the request stopped.", w.subject(),
				strs.Span(seconds(silence))), true))
			w.emit(provider.EventActivity, fmt.Sprintf("stopped request after %s of silence", strs.Span(seconds(silence))))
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

// seconds rounds d to the nearest second with a 1-second minimum for display.
func seconds(d time.Duration) time.Duration {
	return max(d.Round(time.Second), time.Second)
}
