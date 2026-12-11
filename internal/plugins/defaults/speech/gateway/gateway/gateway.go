package gateway

import (
	"context"
	"errors"
	"mime"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

// waiting is the maximum number of queued sentences for a streaming reply.
const waiting = 256

// Register connects the speech subsystem to the messaging gateway.
func Register(registry *gateway.Registry, host *speech.Speech) {
	registry.Register(chats{speech: host})
}

// chats implements gateway.Speech using speech.Speech.
type chats struct {
	speech *speech.Speech
}

// Platforms returns nil because speech registers no messaging platforms.
func (chats) Platforms(*config.Config) []gateway.Platform { return nil }

// Transcribe converts an audio file to text, falling back to a local recognizer if a cloud provider fails.
func (c chats) Transcribe(ctx context.Context, cfg *config.Config, path string, live bool) (string, error) {
	hear := func(job *speech.Job) speech.Transcript {
		if live {
			return job.Recording(ctx, path)
		}
		return job.Settle(job.Transcribe(ctx, path, "", "gateway"))
	}
	job := c.speech.Job(cfg)
	heard := hear(job)
	if !heard.Success {
		if used := job.Recognition(ctx); used.Hindrance == nil && !used.Recognizer.Local {
			if name, ok := c.local(ctx, job); ok {
				local := c.speech.Job(cfg.With(&config.Layer{Values: map[string]any{speechconfig.STTProvider: name}}))
				if again := hear(local); again.Success {
					log.Info().Str("service", used.Name).Str("local", name).
						Msg("Cloud STT failed; using local fallback recognizer")
					heard = again
				}
			}
		}
	}
	switch {
	case !heard.Success:
		return "", errors.New(heard.Error)
	case heard.NoSpeech, heard.Filtered:
		return "", nil
	}
	return strings.TrimSpace(heard.Text), nil
}

// local returns the highest-ranked available local recognizer.
func (c chats) local(ctx context.Context, job *speech.Job) (string, bool) {
	ranked := slices.DeleteFunc(c.speech.Recognizers(job.Config), func(r speech.Recognizer) bool { return !r.Local })
	slices.SortStableFunc(ranked, func(a, b speech.Recognizer) int { return a.Rank - b.Rank })
	for _, recognizer := range ranked {
		if job.RecognizerStanding(ctx, recognizer).Hindrance == nil {
			return recognizer.Name, true
		}
	}
	return "", false
}

// Length returns the duration of the audio file at path.
func (c chats) Length(ctx context.Context, cfg *config.Config, path string) (time.Duration, bool) {
	seconds, ok := c.speech.Job(cfg).Duration(ctx, path)
	return time.Duration(seconds * float64(time.Second)), ok && seconds > 0
}

// Speaks reports whether TTS is currently configured and ready.
func (c chats) Speaks(cfg *config.Config) bool {
	return c.speech.Job(cfg).CanSpeak()
}

// Speak synthesizes text into audio files sized for platform upload limits.
func (c chats) Speak(ctx context.Context, cfg *config.Config, platform, text string) ([]gateway.File, error) {
	job := c.speech.Job(cfg)
	job.Platform = platform
	made := job.TextToSpeech(ctx, speech.Call{Text: text})
	if !made.Success {
		return nil, errors.New(made.Error)
	}
	kind := gateway.Audio
	if made.VoiceCompatible {
		kind = gateway.Voice
	}
	files := make([]gateway.File, 0, len(made.FilePaths))
	for _, path := range made.FilePaths {
		file := gateway.File{Kind: kind, Name: filepath.Base(path), Path: path, MIME: mime.TypeByExtension(strings.ToLower(filepath.Ext(path)))}
		if info, err := os.Stat(path); err == nil {
			file.Size = info.Size()
		}
		if seconds, ok := job.Duration(ctx, path); ok {
			file.Seconds = seconds
		}
		files = append(files, file)
	}
	return files, nil
}

// Voiced converts an audio file into the voice-note format required by platform.
func (c chats) Voiced(ctx context.Context, cfg *config.Config, path, format string) (string, bool) {
	return c.speech.Job(cfg).VoiceNote(ctx, path, format)
}

// Read streams TTS audio incrementally as reply text arrives, chunked into sentences.
func (c chats) Read(ctx context.Context, cfg *config.Config, platform string, into gateway.Talk) gateway.Reading {
	job := c.speech.Job(cfg)
	job.Platform = platform
	ctx, cancel := context.WithCancel(ctx)
	r := &reader{job: job, into: into, ctx: ctx, cancel: cancel, chunker: speech.NewChunker(cfg.GetInt(speechconfig.StreamingMinLen)),
		lines: make(chan string, waiting), done: make(chan struct{}), caught: make(chan struct{}), heard: make(chan struct{})}
	close(r.caught)
	go r.speak()
	return r
}

// reader manages incremental sentence chunking and TTS playback for a reply.
type reader struct {
	job    *speech.Job
	into   gateway.Talk
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	chunker *speech.Chunker
	closed  bool
	// Queued sentences awaiting synthesis; closed when the reply finishes.
	lines chan string
	// Closed after all queued sentences are processed.
	done chan struct{}
	// pending counts the queued sentences not tried yet, and caught is closed while none is.
	pending int
	caught  chan struct{}
	// heard is closed once a clip of the reply reached the player.
	heard   chan struct{}
	sounded sync.Once
}

// queue enqueues sentences for synthesis, dropping excess items if the buffer is full. Caller must hold r.mu.
func (r *reader) queue(sentences []string) {
	for _, sentence := range sentences {
		select {
		case r.lines <- sentence:
			if r.pending == 0 {
				r.caught = make(chan struct{})
			}
			r.pending++
		default:
			log.Warn().Msg("TTS playback queue full; dropping sentence")
		}
	}
}

// tried counts one queued sentence as tried, whether it played or not, and marks the reading caught up when none is left.
func (r *reader) tried() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pending--; r.pending == 0 {
		close(r.caught)
	}
}

// write passes clip bytes to the player and notes the first ones that reach it.
func (r *reader) write(data []byte) error {
	err := r.into.Write(data)
	if err == nil && len(data) > 0 {
		r.sounded.Do(func() { close(r.heard) })
	}
	return err
}

// Sounded implements gateway.Sounding: it waits until a clip of the reply reached the player, every sentence queued so far was
// tried, the reading ended, or ctx ends, and reports whether anything was heard.
func (r *reader) Sounded(ctx context.Context) bool {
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

func (r *reader) Feed(delta string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.queue(r.chunker.Feed(delta))
	}
}

// Restart discards buffered un-chunked text when a reply restarts.
func (r *reader) Restart() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.chunker = speech.NewChunker(r.chunker.Least)
	}
}

func (r *reader) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.queue(r.chunker.Flush())
	}
}

// Close ends streaming playback; if cut is true, remaining queued audio is aborted immediately.
func (r *reader) Close(cut bool) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	if !cut {
		r.queue(r.chunker.Flush())
	}
	close(r.lines)
	r.mu.Unlock()
	if cut {
		// Abort synthesis and stop the audio sink immediately.
		r.cancel()
		if err := r.into.Close(true); err != nil {
			log.Debug().Err(err).Msg("Failed to abort TTS audio sink cleanly")
		}
		return
	}
	// Finish draining queued sentences asynchronously before closing the sink.
	go func() {
		<-r.done
		r.cancel()
		if err := r.into.Close(false); err != nil {
			log.Debug().Err(err).Msg("Failed to close TTS audio sink cleanly")
		}
	}()
}

// speak synthesizes queued sentences in order until closed, cancelled, or interrupted.
func (r *reader) speak() {
	defer close(r.done)
	sink := speech.Sink{Clip: r.into.Clip, Data: r.write}
	for sentence := range r.lines {
		if r.ctx.Err() == nil {
			if err := r.job.Speak(r.ctx, sentence, true, sink); err != nil && r.ctx.Err() == nil {
				if !errors.Is(err, gateway.ErrTalkCut) {
					log.Warn().Err(err).Msg("Failed to synthesize streaming reply")
				}
				r.cancel()
			}
		}
		r.tried()
	}
}
