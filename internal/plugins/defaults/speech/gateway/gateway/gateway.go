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

// Sentences waiting to be read that a reply being read aloud holds at most, the newest text waiting behind them
const waiting = 256

// The chats of the chat apps hear and speak through speech: what people say in voice messages and in rooms is turned into text by the
// recognizer of the profile, and replies are read aloud in its voice
func Register(registry *gateway.Registry, host *speech.Speech) {
	registry.Register(chats{speech: host})
}

// Speech as the chats use it
type chats struct {
	speech *speech.Speech
}

// Speech brings no chat apps of its own
func (chats) Platforms(*config.Config) []gateway.Platform { return nil }

// The words of a recording as the profile's recognizer hears them. A service on the network that fails is tried again with the
// recognizer of this computer, so a voice message is still read when the service is down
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
						Msg("A recording the speech service failed on was read by a recognizer of this computer")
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

// The first recognizer of this computer that can run now, by the order the recognizers are tried in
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

// How long a recording lasts
func (c chats) Length(ctx context.Context, cfg *config.Config, path string) (time.Duration, bool) {
	seconds, ok := c.speech.Job(cfg).Duration(ctx, path)
	return time.Duration(seconds * float64(time.Second)), ok && seconds > 0
}

// Whether the voice of the profile can read aloud now
func (c chats) Speaks(cfg *config.Config) bool {
	return c.speech.Job(cfg).CanSpeak()
}

// The text read aloud into files under the upload limit of the app, voice messages where the voice makes what the app shows as one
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

// The recording as the kind of file an app plays as a voice message, made with ffmpeg where it is of another kind
func (c chats) Voiced(ctx context.Context, cfg *config.Config, path, format string) (string, bool) {
	return c.speech.Job(cfg).VoiceNote(ctx, path, format)
}

// Reads a reply aloud while it is written: the text cut into sentences as speech cuts them, each spoken once it is whole, in order, into
// what the connection plays
func (c chats) Read(ctx context.Context, cfg *config.Config, platform string, into gateway.Talk) gateway.Reading {
	job := c.speech.Job(cfg)
	job.Platform = platform
	ctx, cancel := context.WithCancel(ctx)
	r := &reader{job: job, into: into, ctx: ctx, cancel: cancel, chunker: speech.NewChunker(cfg.GetInt(speechconfig.StreamingMinLen)),
		lines: make(chan string, waiting), done: make(chan struct{})}
	go r.speak()
	return r
}

// One reply being read aloud
type reader struct {
	job    *speech.Job
	into   gateway.Talk
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	chunker *speech.Chunker
	closed  bool
	// Sentences waiting to be spoken, closed once the reply ended
	lines chan string
	// Closed once every sentence was spoken or dropped
	done chan struct{}
}

// Queues sentences to be spoken, the newest dropped when more wait than a reply should ever hold. Called with the reader held
func (r *reader) queue(sentences []string) {
	for _, sentence := range sentences {
		select {
		case r.lines <- sentence:
		default:
			log.Warn().Msg("A reply read aloud fell too far behind, so some of it was left out")
		}
	}
}

func (r *reader) Feed(delta string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.queue(r.chunker.Feed(delta))
	}
}

// Drops what was taken and not handed to the voice yet, a message written again starting from nothing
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

// Ends the reading: what waits is still spoken unless the reply was cut, and what plays it is told the speech ended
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
		// What plays the reply stops at once, whatever the voice still makes of the sentence under way
		r.cancel()
		if err := r.into.Close(true); err != nil {
			log.Debug().Err(err).Msg("What played a reply aloud did not stop cleanly")
		}
		return
	}
	// The voice finishes behind whoever closed, which is the chat's own line of work
	go func() {
		<-r.done
		r.cancel()
		if err := r.into.Close(false); err != nil {
			log.Debug().Err(err).Msg("What played a reply aloud did not end cleanly")
		}
	}()
}

// Speaks the sentences in order until the reply ends, a failure of the voice ending the reading, as does someone talking over it, which
// ends it quietly
func (r *reader) speak() {
	defer close(r.done)
	sink := speech.Sink{Clip: r.into.Clip, Data: r.into.Write}
	for sentence := range r.lines {
		if r.ctx.Err() != nil {
			continue
		}
		if err := r.job.Speak(r.ctx, sentence, true, sink); err != nil && r.ctx.Err() == nil {
			if !errors.Is(err, gateway.ErrTalkCut) {
				log.Warn().Err(err).Msg("A reply could not be read aloud")
			}
			r.cancel()
		}
	}
}
