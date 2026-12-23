package gateway

import (
	"cmp"
	"context"
	"errors"
	"mime"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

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
		file := gateway.File{Kind: kind, Name: filepath.Base(path), Path: path,
			MIME: cmp.Or(speech.VoiceNoteType(filepath.Ext(path)), mime.TypeByExtension(strings.ToLower(filepath.Ext(path))))}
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

// Read reads a reply aloud to a chat app's player while the agent writes it, through the reading voice mode shares.
func (c chats) Read(ctx context.Context, cfg *config.Config, platform string, into gateway.Talk) gateway.Reading {
	job := c.speech.Job(cfg)
	job.Platform = platform
	r := &reader{into: into}
	r.Reading = job.Read(ctx, r)
	return r
}

// reader passes a reading's audio to a chat app's player and closes the player when the reading ends.
type reader struct {
	*speech.Reading
	into gateway.Talk
}

func (r *reader) Sentence(int, string) error { return nil }

func (r *reader) Clip(format string, rate int) error { return r.into.Clip(format, rate) }

func (r *reader) Data(data []byte) error { return r.into.Write(data) }

func (r *reader) Said(int) error { return nil }

// Close ends the reading, after its sentences played or at once when cut is true, and then the player.
func (r *reader) Close(cut bool) {
	r.Reading.Close(cut)
	if cut {
		if err := r.into.Close(true); err != nil {
			log.Debug().Err(err).Msg("Failed to abort TTS audio sink cleanly")
		}
		return
	}
	go func() {
		<-r.Done()
		if err := r.into.Close(false); err != nil {
			log.Debug().Err(err).Msg("Failed to close TTS audio sink cleanly")
		}
	}()
}
