package service

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/mistral/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/compatible"
)

// direct resolves Mistral speech to text for a client calling the service itself through its OpenAI-compatible transcription route.
func direct(ctx context.Context, job *speech.Job) speech.Route {
	apiKey := key(job)
	if apiKey == "" {
		return speech.Relay("Mistral needs an API key.")
	}
	language := job.Text(config.STTLanguage, "")
	model, err := job.Choose(ctx, config.STTModel, modelList(job, config.DefaultBase), kind(speech.KindTranscription, language), "transcription model")
	if err != nil {
		return speech.Relay(err.Error())
	}
	return speech.Route{Direct: true, Wire: compatible.WireTranscriptions, BaseURL: config.DefaultBase + "/v1", Key: apiKey, Model: model,
		Language: language, Timeout: deadline}
}
