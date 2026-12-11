// Package service implements Groq speech-to-text via its OpenAI-compatible API.
package service

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/groq/config"
	openaiservice "github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/openai/service"
	"github.com/nickheyer/icebath/v2/internal/speech"
)

// transcriber specifies the Groq STT model lookup parameters.
var transcriber = openaiservice.Ask{Setting: config.Model, Kind: speech.KindTranscription, What: "transcription model"}

func Register(registry *speech.Registry) {
	registry.Register(speech.Services{Recognizing: []speech.Recognizer{{
		Name: config.Name, Title: "Groq", About: "Very fast with a free tier, needs a Groq API key", Cloud: true, Rank: 3,
		Detected: "Groq API", Warning: "STT provider 'groq' configured but " + config.KeyEnv + " not set",
		Missing: func(_ context.Context, job *speech.Job) string {
			if key(job) == "" {
				return "Groq needs an API key. Set " + config.KeyEnv + " in your keys file."
			}
			return ""
		},
		Model: func(job *speech.Job, model string) string {
			if model = strings.TrimSpace(model); model != "" {
				return model
			}
			chosen, _ := catalog(job).Choose(job.Context(), job, transcriber)
			return chosen
		},
		Language:   func(job *speech.Job) string { return job.Text(config.Language, "") },
		Limit:      limit,
		Transcribe: transcribe,
		Direct: func(ctx context.Context, job *speech.Job) speech.Route {
			if key(job) == "" {
				return speech.Relay("Groq needs an API key.")
			}
			ask := transcriber
			ask.Fits = openaiservice.Speaking(job.Text(config.Language, ""))
			return openaiservice.Hearing(ctx, job, catalog(job), ask)
		},
		Choices: []speech.Choices{speech.Offered(config.Model, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
			if key(job) == "" {
				return nil, speech.Misconfigured("Groq needs an API key to list its models. Set " + config.KeyEnv + " in your keys file.")
			}
			return catalog(job).Offer(ctx, job, speech.KindTranscription)
		}, nil)},
		Setup: speech.Setup{Keys: []string{config.KeyEnv}, Link: "https://console.groq.com/keys", Badge: "free tier"},
	}}})
}

func key(job *speech.Job) string { return job.Key(config.KeyEnv) }

func base(job *speech.Job) string { return job.Text(config.BaseURL, config.DefaultBase) }

// catalog returns Groq's OpenAI-compatible model catalog.
func catalog(job *speech.Job) openaiservice.Catalog {
	return openaiservice.Catalog{Service: config.Name, Base: base(job), Key: key(job)}
}

// limit returns prompt character limits derived from the model's context window (4 chars/token).
func limit(ctx context.Context, job *speech.Job, model string) speech.Limit {
	facts := job.Facts(ctx, catalog(job).List(job), model)
	return speech.Limit{Prompt: facts.Window * 4}
}

func transcribe(ctx context.Context, job *speech.Job, path string, hints speech.Hints) speech.Transcript {
	r := speech.Recognizer{Name: config.Name}
	apiKey := key(job)
	if apiKey == "" {
		return r.Failure(config.KeyEnv + " not set")
	}
	client, err := openaiservice.Client(job, apiKey, base(job))
	if err != nil {
		return r.Failure(err.Error())
	}
	c := catalog(job)
	ask := transcriber
	ask.Start, ask.Fits = hints.Model, openaiservice.Speaking(hints.Language)
	model, err := c.Transcriber(ctx, job, client, ask)
	if err != nil {
		return r.Failure(err.Error())
	}
	t := job.OpenAITranscribe(ctx, r, client, path, model, hints, "Groq", c.Taught(speech.KindTranscription))
	if t.Success {
		c.Worked(job, speech.KindTranscription, model)
	}
	return t
}
