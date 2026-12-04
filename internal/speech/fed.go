package speech

import (
	"context"
	"strings"
	"sync"
	"time"
)

// Pause between two asks for what is left once the audio ended, for a recognizer that answers at once rather than holding the ask
const fedPause = 100 * time.Millisecond

// How a fed live transcription ended: its final transcript heard, cancelled, failed, or out of time
const (
	ListenHeard     = "heard"
	ListenCancelled = "cancelled"
	ListenFailed    = "failed"
	ListenTimeout   = "timeout"
)

// What one feed of a live transcription heard: the words since the last feed, each interim one replacing the interim words before it and
// each final one kept. Whether the recognizer heard the speaker stop. And once it finished after the end of the audio, the whole text it
// heard, empty to take the final words, and whether nothing was said
type Hearing struct {
	Words    []Words
	Ended    bool
	Done     bool
	Text     string
	NoSpeech bool
}

// What a recognizer heard of the speech: interim words stand until others replace them, final ones are kept
type Words struct {
	Text  string
	Final bool
}

// Hands a recognizer the audio of a live transcription in order, one feed at a time: the audio spoken since the last feed, and whether the
// audio ended, a feed of none after the end asking for what is left. Answered with what it heard since
type Feeder func(ctx context.Context, pcm []byte, end bool) (Hearing, error)

// A live transcription fed to a recognizer that hears in feeds, such as one of an extension: the audio sent in order on one worker, all
// that came while a feed was out going in the next, so a slow recognizer gets larger feeds and never two at once. The partial text the
// final words so far and the interim ones after them. The end of the speech said where the recognizer hears it
type Fed struct {
	provider string
	partial  func(string)
	feed     Feeder
	// Told once the transcription is given up before the recognizer finished, so it lets go of it
	abandon func()
	ctx     context.Context
	cancel  context.CancelFunc
	began   time.Time
	mu      sync.Mutex
	// Audio waiting for the next feed, the audio ended, and the wake of the worker
	audio  []byte
	closed bool
	wake   chan struct{}
	// Final words heard, the interim words after them, and the text last handed out
	final   []string
	interim string
	last    string
	// Closed once the recognizer heard the speaker stop
	ended     chan struct{}
	endedOnce sync.Once
	// Closed once the transcription ended, with its transcript and how it ended
	done   chan struct{}
	result Transcript
	how    string
}

// Live transcription of the recognizer named provider fed through feed, its partial text handed to partial as it changes; abandon, when
// given, is told once it is given up. Its worker starts at once on a context of its own, the caller's own ending none of it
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

// Queues audio, dropped once the audio ended or the transcription did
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

// Whether the transcription ended
func (f *Fed) over() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

// Ends the audio and waits for the final transcript, giving the transcription up after the seconds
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

// Stops the transcription, which finishes as cancelled
func (f *Fed) Cancel() {
	f.give(Transcript{Error: "cancelled", Provider: f.provider}, ListenCancelled)
}

// Gives the transcription up before the recognizer finished: its worker stopped and the recognizer told to let go of it
func (f *Fed) give(t Transcript, how string) {
	if f.settle(t, how) {
		f.cancel()
		if f.abandon != nil {
			f.abandon()
		}
	}
}

// Closed once the recognizer heard the speaker stop, which ends a recording there rather than at the silence the microphone hears
func (f *Fed) Ended() <-chan struct{} { return f.ended }

// Closed once the transcription ended
func (f *Fed) Done() <-chan struct{} { return f.done }

// How the transcription ended, once it did: heard, cancelled, failed or timeout. And how long it lasted
func (f *Fed) How() (string, time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.how, time.Since(f.began)
}

// Keeps the first outcome, false for a later one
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

// Worker: feeds the audio as it comes, in order, until the recognizer finished, failed or the transcription was given up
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

// Takes in what a feed heard, the partial text handed out when it changed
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

// Final transcript of a recognizer that finished: the whole text it said, otherwise the final words it heard and any interim ones after
// them; nothing said when it says so or heard nothing
func (f *Fed) transcript(heard Hearing) Transcript {
	f.mu.Lock()
	defer f.mu.Unlock()
	text := strings.TrimSpace(heard.Text)
	if text == "" {
		text = strings.TrimSpace(strings.Join(append(append([]string(nil), f.final...), f.interim), " "))
	}
	return Transcript{Success: true, Text: text, Provider: f.provider, NoSpeech: heard.NoSpeech || text == ""}
}
