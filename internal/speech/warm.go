package speech

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"
)

// Warmth reports how a warm-up readied a speech service.
type Warmth string

const (
	// WarmLoaded means the warm-up loaded the service into memory.
	WarmLoaded Warmth = "loaded"
	// WarmCached means the service was already loaded.
	WarmCached Warmth = "cached"
	// WarmSignalled means a program's warm command ran.
	WarmSignalled Warmth = "warmed"
	// WarmNoop means the service keeps nothing loaded, so there was nothing to warm.
	WarmNoop Warmth = "noop"
	// WarmFailed means the warm-up failed.
	WarmFailed Warmth = "error"
)

// Warmed reports the outcome of warming a speech service ahead of its next use.
type Warmed struct {
	// Service the warm-up targeted, or empty when none is selected.
	Provider string
	// Ready is true when the service can run without a cold start.
	Ready  bool
	Action Warmth
	// Error explains the failure when Action is WarmFailed.
	Error   string
	Elapsed time.Duration
}

// WarmRecognizer loads the profile's speech-to-text engine into the slot the next transcription reads, so a recording that starts now does
// not pay the cold load inside its timeout. It blocks until the load ends and reports failures in the result instead of returning them.
// Nothing here unloads the engine: other clients share it, and the recognizer's own idle setting governs eviction.
func (j *Job) WarmRecognizer(ctx context.Context) Warmed {
	r := j.recognition(ctx)
	recognizer := r.Recognizer
	out := Warmed{Provider: r.Name, Action: WarmNoop}
	switch {
	case recognizer.Name == "":
		return out
	case recognizer.Warm == nil:
		// Programs and local commands start a fresh process for each recording, so they are as ready as they get; online services keep
		// nothing on this computer.
		out.Ready = (recognizer.Program || recognizer.Local) && r.Hindrance == nil
		return out
	case r.Hindrance != nil:
		out.Action, out.Error = WarmFailed, r.Hindrance.Sentence()
		return out
	}
	started := time.Now()
	warmth, err := recognizer.Warm(ctx, j, Hints{Model: j.model(recognizer, ""), Language: j.language(recognizer)})
	out.Elapsed = time.Since(started)
	if err != nil {
		log.Warn().Msgf("[STT] warm-up for %s failed: %s", recognizer.Name, err)
		out.Action, out.Error = WarmFailed, err.Error()
		return out
	}
	out.Ready, out.Action = true, warmth
	log.Info().Msgf("[STT] warm-up %s: %s in %dms", recognizer.Name, warmth, out.Elapsed.Milliseconds())
	return out
}

// warmVoice invokes the active reply voice's Warm hook and reports the outcome, returning an error if no voice is available.
func (s *Speech) warmVoice(ctx context.Context, job *Job) Warmed {
	voice, name, ok := job.speaker()
	out := Warmed{Provider: name, Action: WarmNoop}
	if !ok {
		out.Action, out.Error = WarmFailed, unspoken(name)
		return out
	}
	if voice.Warm == nil {
		return out
	}
	s.used(voice.Name)
	started := time.Now()
	warmth, err := voice.Warm(ctx, job)
	out.Elapsed = time.Since(started)
	if err != nil {
		log.Warn().Msgf("[TTS] warm-up for %s failed: %s", voice.Name, err)
		out.Action, out.Error = WarmFailed, err.Error()
		return out
	}
	out.Ready, out.Action = true, warmth
	log.Info().Msgf("[TTS] warm-up %s: %s in %dms", voice.Name, warmth, out.Elapsed.Milliseconds())
	return out
}

// Cached returns WarmCached when a resident load found its model already loaded, else WarmLoaded.
func Cached(cached bool) Warmth {
	if cached {
		return WarmCached
	}
	return WarmLoaded
}
