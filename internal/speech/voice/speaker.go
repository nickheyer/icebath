package voice

import (
	"context"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/portaudio"
)

const (
	// Number of streaming TTS sentences prefetched concurrently
	prefetch = 3
	// Number of file-based TTS sentences queued ahead of playback
	ahead = 2
	// Maximum PortAudio stream reinit attempts before falling back to temp files
	reinits = 3
)

// sentence buffers streamed audio clips for one spoken sentence.
type sentence struct {
	clips chan *clip
	// Set once the first clip arrives
	heard atomic.Bool
}

// speaker splits streaming response text into sentences, synthesizes TTS, and plays clips in order.
type speaker struct {
	mode *Mode
	// Voice profile ID
	profile string
	ctx     context.Context
	cancel  context.CancelFunc
	live    bool
	// Closed to cancel playback
	stop     chan struct{}
	stopOnce sync.Once
	// Closed once all queued audio finishes or is canceled
	done chan struct{}

	mu      sync.Mutex
	text    []string
	ended   bool
	wake    chan struct{}
	chunker *speech.Chunker
	queue   chan *sentence
	slots   chan struct{}
	// Completion signal for the previous sentence in sequential file mode
	last chan struct{}
	// Count of sentences with received audio not yet finished playing
	ready  atomic.Int32
	device bool
	stream *portaudio.Stream
	rate   int
	reinit int
}

// newSpeaker starts sentence splitting, TTS synthesis, and audio playback for a reply.
func newSpeaker(m *Mode, ctx context.Context, profile string, least int, live bool) *speaker {
	ctx, cancel := context.WithCancel(ctx)
	s := &speaker{mode: m, profile: profile, ctx: ctx, cancel: cancel, live: live, stop: make(chan struct{}), done: make(chan struct{}), wake: make(chan struct{}, 1),
		chunker: speech.NewChunker(least), queue: make(chan *sentence, ahead), slots: make(chan struct{}, prefetch)}
	if live {
		s.queue = make(chan *sentence, 1024)
	}
	go s.split()
	go s.play()
	return s
}

func (s *speaker) stopped() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

func (s *speaker) nudge() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// add appends response text to the chunker.
func (s *speaker) add(text string) {
	s.mu.Lock()
	if !s.ended {
		s.text = append(s.text, text)
	}
	s.mu.Unlock()
	s.nudge()
}

// finish marks response text complete so remaining buffered text is spoken.
func (s *speaker) finish() {
	s.mu.Lock()
	s.ended = true
	s.mu.Unlock()
	s.nudge()
}

// halt cancels TTS synthesis and playback immediately.
func (s *speaker) halt() {
	s.stopOnce.Do(func() { close(s.stop) })
	s.cancel()
	s.finish()
}

// pending reports whether speech synthesis or playback is still in progress.
func (s *speaker) pending() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

// audible reports whether speech audio is ready or playing.
func (s *speaker) audible() bool {
	return !s.stopped() && s.ready.Load() > 0
}

// split chunks incoming text into sentences and queues each for synthesis, flushing partial text after 500 ms if over 100 chars.
func (s *speaker) split() {
	defer close(s.queue)
	for {
		s.mu.Lock()
		batch, ended := s.text, s.ended
		s.text = nil
		s.mu.Unlock()
		for _, delta := range batch {
			for _, line := range s.chunker.Feed(delta) {
				s.say(line)
			}
		}
		if ended {
			for _, line := range s.chunker.Flush() {
				s.say(line)
			}
			return
		}
		select {
		case <-s.wake:
		case <-s.stop:
			return
		case <-time.After(500 * time.Millisecond):
			for _, line := range s.chunker.Spill(100) {
				s.say(line)
			}
		}
	}
}

// say trims a sentence, records it for echo cancellation, and starts background synthesis.
func (s *speaker) say(line string) {
	if s.stopped() {
		return
	}
	cleaned := strings.TrimSpace(line)
	if cleaned == "" {
		return
	}
	s.mode.noteSpoken(cleaned)
	if s.live {
		select {
		case s.slots <- struct{}{}:
		case <-s.stop:
			return
		}
	}
	next := &sentence{clips: make(chan *clip, 16)}
	prev, fetched := s.last, make(chan struct{})
	s.last = fetched
	go s.fetch(next, cleaned, prev, fetched)
	select {
	case s.queue <- next:
	case <-s.stop:
	}
}

// fetch synthesizes audio for one sentence and sends clips to the playback queue.
func (s *speaker) fetch(next *sentence, text string, prev, fetched chan struct{}) {
	defer close(fetched)
	defer close(next.clips)
	if s.live {
		defer func() { <-s.slots }()
	} else if prev != nil {
		select {
		case <-prev:
		case <-s.stop:
			return
		}
	}
	if s.stopped() {
		return
	}
	err := s.mode.backend.speak(s.ctx, s.profile, text, s.live, func(c *clip) {
		if next.heard.CompareAndSwap(false, true) {
			s.ready.Add(1)
		}
		select {
		case next.clips <- c:
		case <-s.stop:
		}
	})
	switch {
	case s.stopped():
		if s.live && next.heard.Load() {
			log.Info().Msg("TTS cut: prefetch cancelled mid-sentence, partial audio only")
		}
	case err == nil:
	case !s.live:
		log.Warn().Msgf("Sync per-sentence TTS synthesis failed: %s", err)
	case next.heard.Load():
		log.Warn().Msgf("TTS CUT: streaming TTS prefetch failed mid-sentence (partial audio only): %s", err)
	default:
		log.Warn().Msgf("Streaming TTS synthesis failed: %s", err)
	}
}

// play consumes synthesized sentences in order, streaming PCM when supported or using temp files.
func (s *speaker) play() {
	defer close(s.done)
	defer s.cancel()
	defer s.closeStream()
	if s.live {
		s.device = usable()
	}
	for next := range s.queue {
		for c := range next.clips {
			if s.stopped() {
				drain(c)
				continue
			}
			switch {
			case c.format == "pcm" && s.device:
				s.pcm(c)
			case c.format == "pcm":
				s.file(c, "wav")
			default:
				s.file(c, c.format)
			}
		}
		if next.heard.Load() {
			s.ready.Add(-1)
		}
	}
}

// usable reports whether PortAudio output streaming is supported.
func usable() bool {
	if !deviceOutput() {
		return false
	}
	if _, err := audio(); err != nil {
		log.Debug().Msgf("PortAudio unavailable, falling back to temp files: %s", err)
		return false
	}
	return true
}

func drain(c *clip) {
	for range c.data {
	}
}

// pcm writes a PCM clip to the PortAudio output stream, falling back to temp files if the stream fails.
func (s *speaker) pcm(c *clip) {
	s.mode.player.mark(true)
	defer s.mode.player.mark(false)
	var odd []byte
	opened := false
	for chunk := range c.data {
		if s.stopped() {
			continue
		}
		buf := append(odd, chunk...)
		aligned := len(buf) - len(buf)%2
		odd = append([]byte(nil), buf[aligned:]...)
		if aligned == 0 {
			continue
		}
		if !opened {
			if !s.ensure(c.rate) {
				s.fallback(c, buf)
				return
			}
			opened = true
		}
		if _, err := s.stream.Write(samplesOf(buf[:aligned])); err != nil {
			log.Warn().Msgf("PortAudio write failed, attempting stream reinit: %s", err)
			if !s.repair() {
				drain(c)
				return
			}
			s.stream.Write(samplesOf(buf[:aligned]))
		}
	}
}

// fallback writes the remaining PCM clip chunks to a temporary WAV file and plays it.
func (s *speaker) fallback(c *clip, head []byte) {
	rest := &clip{format: c.format, rate: c.rate, data: make(chan []byte, 1)}
	go func() {
		defer close(rest.data)
		rest.data <- head
		for chunk := range c.data {
			rest.data <- chunk
		}
	}()
	s.file(rest, "wav")
}

func openOutput(rate int) (*portaudio.Stream, error) {
	pa, err := audio()
	if err != nil {
		return nil, err
	}
	stream, err := pa.OpenOutput(portaudio.StreamParams{SampleRate: float64(rate), Channels: 1})
	if err != nil {
		return nil, err
	}
	if err := stream.Start(); err != nil {
		stream.Close()
		return nil, err
	}
	return stream, nil
}

// ensure opens or reopens the PortAudio output stream for the requested sample rate.
func (s *speaker) ensure(rate int) bool {
	if s.stream != nil && s.rate == rate {
		return true
	}
	if s.stream == nil && s.reinit >= reinits {
		return false
	}
	s.closeStream()
	stream, err := openOutput(rate)
	if err != nil {
		log.Warn().Msgf("PortAudio output stream failed: %s", err)
		s.reinit = reinits
		return false
	}
	s.stream, s.rate = stream, rate
	return true
}

// repair attempts to reopen the PortAudio output stream after a write error.
func (s *speaker) repair() bool {
	s.closeStream()
	if s.reinit >= reinits {
		log.Warn().Msgf("TTS: PortAudio reinit exhausted after %d attempts, falling back to tempfile for remaining sentences", reinits)
		return false
	}
	s.reinit++
	stream, err := openOutput(s.rate)
	if err != nil {
		log.Warn().Msgf("TTS: PortAudio stream reinit failed: %s", err)
		return false
	}
	log.Info().Msg("TTS: PortAudio output stream reinitialized after error")
	s.stream = stream
	return true
}

func (s *speaker) closeStream() {
	if s.stream != nil {
		if s.stopped() {
			s.stream.Abort()
		} else {
			s.stream.Stop()
		}
		s.stream.Close()
		s.stream = nil
	}
}

// file buffers a clip, wraps PCM as WAV if needed, and plays it via a temporary file.
func (s *speaker) file(c *clip, format string) {
	var data []byte
	for chunk := range c.data {
		data = append(data, chunk...)
	}
	if s.stopped() || len(data) == 0 {
		return
	}
	if c.format == "pcm" {
		data = speech.WAV(data[:len(data)-len(data)%2], c.rate, channels, sampleBits)
	}
	file, err := os.CreateTemp("", "icebath-speech-*."+format)
	if err != nil {
		log.Warn().Msgf("Temp-file TTS fallback failed: %s", err)
		return
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		log.Warn().Msgf("Temp-file TTS fallback failed: %s", err)
		return
	}
	s.mode.player.Play(file.Name())
}
