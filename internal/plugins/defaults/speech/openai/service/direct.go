package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/openai/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
)

// Wire shapes clients speak when they call an OpenAI-compatible audio service directly.
const (
	// WireTranscriptions is a multipart POST of the recording to {base}/audio/transcriptions with a bearer key.
	WireTranscriptions = "openai-multipart"
	// WireSpeech is a JSON POST of the text to {base}/audio/speech with a bearer key, answered with audio.
	WireSpeech = "openai-speech"
)

// root returns the catalog base URL without a trailing slash.
func (c Catalog) root() string {
	return strings.TrimRight(strings.TrimSpace(c.Base), "/")
}

// bearer returns the catalog key, or empty for private servers that need none.
func (c Catalog) bearer() string {
	if c.Key == keyless {
		return ""
	}
	return c.Key
}

// Hearing builds a direct client route to an OpenAI-compatible transcription service, choosing the model the server would use.
func Hearing(ctx context.Context, job *speech.Job, c Catalog, ask Ask) speech.Route {
	model, err := c.Choose(ctx, job, ask)
	if err != nil {
		return speech.Relay(err.Error())
	}
	return speech.Route{Direct: true, Wire: WireTranscriptions, BaseURL: c.root(), Key: c.bearer(), Model: model,
		Timeout: time.Duration(job.Seconds(config.Timeout, time.Second) * float64(time.Second))}
}

// Voicing builds a direct client route to an OpenAI-compatible speech service. A speed of 1 or less than 0 leaves the service default.
func Voicing(c Catalog, model, voice string, speed float64, extra map[string]any) speech.Route {
	route := speech.Route{Direct: true, Wire: WireSpeech, BaseURL: c.root(), Key: c.bearer(), Model: model, Voice: voice}
	if speed > 0 && speed != 1 {
		route.Speed = max(0.25, min(4, speed))
	}
	if len(extra) > 0 {
		route.Extra = make(map[string]string, len(extra))
		for name, value := range extra {
			route.Extra[name] = fmt.Sprint(value)
		}
	}
	return route
}

// direct resolves OpenAI transcription for a client calling the service itself.
func direct(ctx context.Context, job *speech.Job) speech.Route {
	c, _, err := listener(job)
	if err != nil {
		return speech.Relay(err.Error())
	}
	ask := transcriber
	ask.Fits = Speaking(job.Text(config.STTLanguage, ""))
	return Hearing(ctx, job, c, ask)
}

// voiced resolves OpenAI speech for a client calling the service itself.
func voiced(ctx context.Context, job *speech.Job) speech.Route {
	c, _, err := speaker(job)
	if err != nil {
		return speech.Relay(err.Error())
	}
	model, err := c.Choose(ctx, job, speechModel)
	if err != nil {
		return speech.Relay(err.Error())
	}
	speed, _ := job.Speed(speech.Request{}, config.Speed)
	return Voicing(c, model, c.Voice(ctx, job, config.TTSVoice, model), speed, Extra(job))
}
