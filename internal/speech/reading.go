package speech

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// Reading limits.
const (
	// prefetch is the number of streaming sentences synthesized at the same time
	prefetch = 3
	// ahead is the number of whole-file sentences synthesized before the one playing finishes, the one playing included
	ahead = 3
	// spillAfter is how long the reply may pause before buffered text longer than spillOver is spoken without a sentence end
	spillAfter = 500 * time.Millisecond
	spillOver  = 100
	// sentenceQueue bounds the sentences waiting to be played
	sentenceQueue = 1024
)

// Voicing receives the sentences of a reading in order, each followed by its audio, from one goroutine. An error from any method ends
// the reading at once.
type Voicing interface {
	// Sentence starts sentence index, counted from 0 within the reading, with its text, before any of its audio.
	Sentence(index int, text string) error
	// Clip starts a clip of the current sentence: "pcm" for 16-bit mono samples at rate, or a file extension.
	Clip(format string, rate int) error
	// Data passes bytes of the current clip.
	Data(data []byte) error
	// Said ends sentence index after all of its audio.
	Said(index int) error
}

// Reading reads a reply aloud while it is written: it cuts the text into sentences, synthesizes them ahead of playback (three at once
// for a voice that streams, one after another for a voice that makes files), and passes each sentence and its audio to a Voicing in
// order. Chat-app voice rooms and voice mode share it.
type Reading struct {
	job    *Job
	into   Voicing
	live   bool
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	chunker *Chunker
	spill   *time.Timer
	pending []*voiced
	next    int
	ended   bool
	wake    chan struct{}
	// queued counts the sentences not tried yet, and caught is closed while none is
	queued int
	caught chan struct{}

	stop    chan struct{}
	stopped sync.Once
	order   chan *voiced
	slots   chan struct{}
	done    chan struct{}
	heard   chan struct{}
	sounded sync.Once
}

// voiced is one sentence of a reading and the audio its synthesis makes.
type voiced struct {
	index   int
	text    string
	clips   chan *voicedClip
	fetched chan struct{}
	// started is set once the first clip arrives
	started atomic.Bool
}

// voicedClip is one clip of a sentence.
type voicedClip struct {
	format string
	rate   int
	data   chan []byte
}

// Read starts reading a reply aloud into into. The voice streams PCM when it can. Feed it the reply as it is written, then Close it.
func (j *Job) Read(ctx context.Context, into Voicing) *Reading {
	ctx, cancel := context.WithCancel(ctx)
	live := j.Streams()
	r := &Reading{job: j, into: into, live: live, ctx: ctx, cancel: cancel, chunker: NewChunker(j.Config.GetInt(speechconfig.StreamingMinLen)),
		wake: make(chan struct{}, 1), caught: make(chan struct{}), stop: make(chan struct{}), order: make(chan *voiced, sentenceQueue),
		done: make(chan struct{}), heard: make(chan struct{})}
	close(r.caught)
	if live {
		r.slots = make(chan struct{}, prefetch)
	} else {
		r.slots = make(chan struct{}, ahead)
	}
	go r.dispatch()
	go r.play()
	return r
}

// Streams reports whether the reading's voice streams PCM.
func (r *Reading) Streams() bool { return r.live }

// Done is closed once every sentence was played or the reading was cut.
func (r *Reading) Done() <-chan struct{} { return r.done }

// Feed adds delta, the new text at the end of the reply, and queues each sentence it completes. Text that pauses for 500 ms is
// spoken up to its last word once more than 100 characters wait.
func (r *Reading) Feed(delta string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ended {
		return
	}
	r.queue(r.chunker.Feed(delta))
	if r.spill == nil {
		r.spill = time.AfterFunc(spillAfter, r.spilled)
		return
	}
	r.spill.Reset(spillAfter)
}

// spilled speaks buffered text that waited spillAfter without a sentence end.
func (r *Reading) spilled() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ended {
		r.queue(r.chunker.Spill(spillOver))
	}
}

// Restart drops the text not spoken yet because the agent writes the reply again.
func (r *Reading) Restart() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ended {
		r.chunker = NewChunker(r.chunker.Least)
	}
}

// Flush speaks the rest of a message that is complete.
func (r *Reading) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.ended {
		r.queue(r.chunker.Flush())
	}
}

// Close ends the reading: after every fed sentence is spoken, or at once when cut is true.
func (r *Reading) Close(cut bool) {
	r.mu.Lock()
	if !r.ended {
		r.ended = true
		if !cut {
			r.queue(r.chunker.Flush())
		}
		if r.spill != nil {
			r.spill.Stop()
		}
	}
	r.mu.Unlock()
	r.nudge()
	if cut {
		r.halt()
	}
}

// halt stops synthesis and playback.
func (r *Reading) halt() {
	r.stopped.Do(func() { close(r.stop) })
	r.cancel()
}

// halted reports whether the reading was cut.
func (r *Reading) halted() bool {
	select {
	case <-r.stop:
		return true
	default:
		return false
	}
}

// nudge wakes the dispatcher.
func (r *Reading) nudge() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// queue adds sentences to the reading. r.mu is held.
func (r *Reading) queue(sentences []string) {
	for _, line := range sentences {
		text := strings.TrimSpace(line)
		if text == "" {
			continue
		}
		r.pending = append(r.pending, &voiced{index: r.next, text: text, clips: make(chan *voicedClip, 16), fetched: make(chan struct{})})
		r.next++
		if r.queued == 0 {
			r.caught = make(chan struct{})
		}
		r.queued++
	}
	if len(sentences) > 0 {
		r.nudge()
	}
}

// tried counts one sentence as tried, whether it played or not.
func (r *Reading) tried() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.queued > 0 {
		if r.queued--; r.queued == 0 {
			close(r.caught)
		}
	}
}

// Sounded waits until audio of the reading reached the Voicing, every sentence queued so far was tried, the reading ended, or ctx
// ends, and reports whether any audio was heard.
func (r *Reading) Sounded(ctx context.Context) bool {
	r.mu.Lock()
	caught := r.caught
	r.mu.Unlock()
	select {
	case <-r.heard:
		return true
	case <-caught:
	case <-r.done:
	case <-ctx.Done():
	}
	select {
	case <-r.heard:
		return true
	default:
		return false
	}
}

// dispatch starts the synthesis of each queued sentence as a slot frees and hands the sentences to the player in order.
func (r *Reading) dispatch() {
	defer close(r.order)
	var previous *voiced
	for {
		r.mu.Lock()
		var next *voiced
		if len(r.pending) > 0 {
			next = r.pending[0]
			r.pending = r.pending[1:]
		}
		ended := r.ended
		r.mu.Unlock()
		if next == nil {
			if ended {
				return
			}
			select {
			case <-r.wake:
				continue
			case <-r.stop:
				return
			}
		}
		select {
		case r.slots <- struct{}{}:
		case <-r.stop:
			return
		}
		select {
		case r.order <- next:
		case <-r.stop:
			return
		}
		go r.fetch(next, previous)
		previous = next
	}
}

// fetch synthesizes one sentence into its clips. A streaming voice frees its slot when the synthesis ends, and whole-file synthesis
// waits for the sentence before it.
func (r *Reading) fetch(s, previous *voiced) {
	defer close(s.fetched)
	defer close(s.clips)
	if r.live {
		defer func() { <-r.slots }()
	} else if previous != nil {
		select {
		case <-previous.fetched:
		case <-r.stop:
			return
		}
	}
	if r.halted() {
		return
	}
	var current *voicedClip
	sink := Sink{
		Clip: func(format string, rate int) error {
			if current != nil {
				close(current.data)
			}
			current = &voicedClip{format: format, rate: rate, data: make(chan []byte, 256)}
			s.started.Store(true)
			select {
			case s.clips <- current:
				return nil
			case <-r.stop:
				return context.Canceled
			}
		},
		Data: func(data []byte) error {
			if current == nil {
				return errors.New("Speech data arrived before its clip.")
			}
			select {
			case current.data <- data:
				return nil
			case <-r.stop:
				return context.Canceled
			}
		},
	}
	err := r.job.Speak(r.ctx, s.text, r.live, sink)
	if current != nil {
		close(current.data)
	}
	switch {
	case r.halted():
		if s.started.Load() {
			log.Info().Msg("TTS cut: prefetch cancelled mid-sentence, partial audio only")
		}
	case err == nil:
	case s.started.Load():
		log.Warn().Msgf("TTS CUT: streaming TTS prefetch failed mid-sentence (partial audio only): %s", err)
	default:
		log.Warn().Msgf("TTS synthesis failed: %s", err)
	}
}

// play passes the sentences and their audio to the Voicing in order. A whole-file sentence frees its slot once it was played.
func (r *Reading) play() {
	defer close(r.done)
	defer r.cancel()
	for s := range r.order {
		r.voice(s)
		if !r.live {
			<-r.slots
		}
		r.tried()
	}
}

// voice passes one sentence to the Voicing, or drains it when the reading was cut.
func (r *Reading) voice(s *voiced) {
	failed := r.halted()
	if !failed {
		if err := r.into.Sentence(s.index, s.text); err != nil {
			r.fail(err)
			failed = true
		}
	}
	for c := range s.clips {
		if !failed {
			if err := r.into.Clip(c.format, c.rate); err != nil {
				r.fail(err)
				failed = true
			}
		}
		for data := range c.data {
			if failed || r.halted() {
				failed = true
				continue
			}
			if err := r.into.Data(data); err != nil {
				r.fail(err)
				failed = true
				continue
			}
			if len(data) > 0 {
				r.sounded.Do(func() { close(r.heard) })
			}
		}
	}
	if !failed {
		if err := r.into.Said(s.index); err != nil {
			r.fail(err)
		}
	}
}

// fail ends the reading after the Voicing refused audio.
func (r *Reading) fail(err error) {
	if !errors.Is(err, context.Canceled) {
		log.Debug().Err(err).Msg("Reading aloud stopped")
	}
	r.mu.Lock()
	r.ended = true
	r.mu.Unlock()
	r.halt()
}
