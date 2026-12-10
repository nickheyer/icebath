package speech

import (
	"context"
	"strings"
	"sync"
	"time"
)

// fedPause is the polling interval after audio ends when a recognizer returns immediately without blocking.
const fedPause = 100 * time.Millisecond

// Outcome codes for a fed live transcription session.
const (
	ListenHeard     = "heard"
	ListenCancelled = "cancelled"
	ListenFailed    = "failed"
	ListenTimeout   = "timeout"
)

// Hearing stores a single feeder response: incremental/final word segments, speech-end flag, completion state, and final text.
type Hearing struct {
	Words    []Words
	Ended    bool
	Done     bool
	Text     string
	NoSpeech bool
}

// Words represents an interim or final transcript segment.
type Words struct {
	Text  string
	Final bool
}

// Feeder sends incremental PCM audio (or empty with end=true after audio stops) and returns recognition updates.
type Feeder func(ctx context.Context, pcm []byte, end bool) (Hearing, error)

// Fed manages a sequential live transcription worker, coalescing audio chunks while feeds are in flight
// and reporting partial and endpointed updates.
type Fed struct {
	provider string
	partial  func(string)
	feed     Feeder
	// Called once if the session is aborted before the recognizer finishes.
	abandon func()
	ctx     context.Context
	cancel  context.CancelFunc
	began   time.Time
	mu      sync.Mutex
	// Buffered PCM audio, stream-end flag, and worker wake signal.
	audio  []byte
	closed bool
	wake   chan struct{}
	// Accumulated final segments, current interim segment, and last emitted partial text.
	final   []string
	interim string
	last    string
	// Closed when the recognizer detects end of speech.
	ended     chan struct{}
	endedOnce sync.Once
	// Closed when the session finishes with a transcript and outcome.
	done   chan struct{}
	result Transcript
	how    string
}

// Feeding starts a fed live transcription worker on an independent context; abandon is called if aborted early.
func Feeding(ctx context.Context, provider string, partial func(string), feed Feeder, abandon func()) *Fed {
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	f := &Fed{provider: provider, partial: partial, feed: feed, abandon: abandon, ctx: ctx, cancel: cancel, began: time.Now(),
		wake: make(chan struct{}, 1), ended: make(chan struct{}), done: make(chan struct{})}
	go f.run()
	return f
}

func (f *Fed) nudge() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// Push appends PCM audio to the feed buffer unless the stream or session has ended.
func (f *Fed) Push(pcm []byte) {
	if len(pcm) == 0 {
		return
	}
	f.mu.Lock()
	if !f.closed && !f.over() {
		f.audio = append(f.audio, pcm...)
	}
	f.mu.Unlock()
	f.nudge()
}

// over reports whether the session has finished.
func (f *Fed) over() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

// Finish marks the audio stream ended and waits up to timeout seconds for the final transcript.
func (f *Fed) Finish(timeout float64) Transcript {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	f.nudge()
	select {
	case <-f.done:
	case <-time.After(time.Duration(timeout * float64(time.Second))):
		f.give(Transcript{Error: "live transcription timed out", Provider: f.provider}, ListenTimeout)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.result
}

// Cancel aborts the session with ListenCancelled.
func (f *Fed) Cancel() {
	f.give(Transcript{Error: "cancelled", Provider: f.provider}, ListenCancelled)
}

// give finalizes the session early, cancels its worker context, and invokes abandon.
func (f *Fed) give(t Transcript, how string) {
	if f.settle(t, how) {
		f.cancel()
		if f.abandon != nil {
			f.abandon()
		}
	}
}

// Ended returns a channel closed when the recognizer detects the speaker has stopped.
func (f *Fed) Ended() <-chan struct{} { return f.ended }

// Done returns a channel closed when the transcription finishes.
func (f *Fed) Done() <-chan struct{} { return f.done }

// How returns the final outcome code and total elapsed duration.
func (f *Fed) How() (string, time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.how, time.Since(f.began)
}

// settle records the first final transcript and outcome and closes Done.
func (f *Fed) settle(t Transcript, how string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.over() {
		return false
	}
	f.result, f.how = t, how
	close(f.done)
	return true
}

// run feeds queued audio chunks sequentially until the recognizer completes, fails, or is cancelled.
func (f *Fed) run() {
	defer f.cancel()
	for {
		f.mu.Lock()
		pcm, end := f.audio, f.closed
		f.audio = nil
		f.mu.Unlock()
		if len(pcm) == 0 && !end {
			select {
			case <-f.wake:
				continue
			case <-f.ctx.Done():
				return
			}
		}
		heard, err := f.feed(f.ctx, pcm, end)
		if f.ctx.Err() != nil {
			return
		}
		if err != nil {
			f.settle(Transcript{Error: err.Error(), Provider: f.provider}, ListenFailed)
			return
		}
		f.hear(heard)
		if heard.Done {
			f.settle(f.transcript(heard), ListenHeard)
			return
		}
		if end && len(heard.Words) == 0 {
			select {
			case <-time.After(fedPause):
			case <-f.ctx.Done():
				return
			}
		}
	}
}

// hear processes incremental updates from a feed response and invokes partial when text changes.
func (f *Fed) hear(heard Hearing) {
	if heard.Ended {
		f.endedOnce.Do(func() { close(f.ended) })
	}
	f.mu.Lock()
	for _, words := range heard.Words {
		text := strings.TrimSpace(words.Text)
		switch {
		case words.Final && text != "":
			f.final, f.interim = append(f.final, text), ""
		case words.Final:
			f.interim = ""
		default:
			f.interim = text
		}
	}
	text := strings.TrimSpace(strings.Join(append(append([]string(nil), f.final...), f.interim), " "))
	changed := text != "" && text != f.last
	if changed {
		f.last = text
	}
	f.mu.Unlock()
	if changed && f.partial != nil {
		f.partial(text)
	}
}

// transcript builds the final Transcript from heard, falling back to accumulated final and interim words.
func (f *Fed) transcript(heard Hearing) Transcript {
	f.mu.Lock()
	defer f.mu.Unlock()
	text := strings.TrimSpace(heard.Text)
	if text == "" {
		text = strings.TrimSpace(strings.Join(append(append([]string(nil), f.final...), f.interim), " "))
	}
	return Transcript{Success: true, Text: text, Provider: f.provider, NoSpeech: heard.NoSpeech || text == ""}
}
