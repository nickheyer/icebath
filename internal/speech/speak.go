package speech

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

// Maximum PCM bytes streamed for a single sentence before truncating.
const sentenceCap = 16 << 20

// Sink receives synthesized audio clip headers and data chunks for playback.
type Sink struct {
	Clip func(format string, rate int) error
	Data func(data []byte) error
}

// streamer returns the active streaming voice, or false if speech uses whole-file synthesis.
func (j *Job) streamer() (Voice, bool) {
	choice := Normal(j.Config.GetString(speechconfig.StreamingProvider))
	if choice == speechconfig.AutoStreaming {
		voices := slices.DeleteFunc(j.Speech.Voices(j.Config), func(v Voice) bool { return v.Stream == nil })
		slices.SortStableFunc(voices, func(a, b Voice) int { return a.Stream.Rank - b.Stream.Rank })
		for _, voice := range voices {
			if voice.Stream.Ready == nil || voice.Stream.Ready(j) {
				return voice, true
			}
		}
		return Voice{}, false
	}
	voice, ok := j.Speech.Voice(j.Config, choice)
	if !ok || voice.Stream == nil || voice.Stream.Ready != nil && !voice.Stream.Ready(j) {
		return Voice{}, false
	}
	return voice, true
}

// Streams reports whether the profile uses live PCM streaming.
func (j *Job) Streams() bool {
	_, ok := j.streamer()
	return ok
}

// Speak synthesizes one pre-cleaned sentence to sink via live PCM streaming (when enabled and supported) or whole-file TTS.
func (j *Job) Speak(ctx context.Context, text string, live bool, sink Sink) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if voice, ok := j.streamer(); live && ok {
		return j.stream(ctx, voice, text, sink)
	}
	dir, err := os.MkdirTemp(j.Scratch(), "icebath-speech-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	outcome := j.TextToSpeech(ctx, Call{Text: text, OutputPath: filepath.Join(dir, "speech.mp3"), Speech: true})
	if !outcome.Success {
		return errors.New(outcome.Error)
	}
	for _, path := range outcome.FilePaths {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := sink.Clip(strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), "."), 0); err != nil {
			return err
		}
		if err := sink.Data(data); err != nil {
			return err
		}
	}
	return nil
}

// stream synthesizes one sentence as PCM, splitting into pieces if it exceeds the voice limit.
func (j *Job) stream(ctx context.Context, voice Voice, text string, sink Sink) error {
	for _, piece := range Split(text, j.speakerLimit()) {
		if err := j.streamPiece(ctx, voice, piece, sink); err != nil {
			return err
		}
	}
	return nil
}

// streamPiece streams PCM for one text piece, truncating at sentenceCap bytes.
func (j *Job) streamPiece(ctx context.Context, voice Voice, text string, sink Sink) error {
	pcm, err := voice.Stream.Open(ctx, j, text)
	if err != nil {
		return fmt.Errorf("streaming TTS synthesis failed: %w", err)
	}
	if pcm.Stop != nil {
		defer pcm.Stop()
	}
	if err := sink.Clip("pcm", pcm.Rate); err != nil {
		return err
	}
	total := 0
	for chunk, err := range pcm.Chunks {
		if err != nil {
			return fmt.Errorf("streaming TTS failed mid-sentence: %w", err)
		}
		if total += len(chunk); total > sentenceCap {
			log.Warn().Msgf("%s exceeded %d bytes for one sentence; truncating", cmp.Or(voice.Stream.Label, voice.Title+" streaming TTS"),
				sentenceCap)
			return nil
		}
		if err := sink.Data(chunk); err != nil {
			return err
		}
	}
	return nil
}
