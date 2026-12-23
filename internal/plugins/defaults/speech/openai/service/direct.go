package service

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/openai/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/compatible"
)

// direct resolves OpenAI transcription for a client calling the service itself, naming only a model the service has proven.
func direct(ctx context.Context, job *speech.Job) speech.Route {
	c, client, err := listener(job)
	if err != nil {
		return speech.Relay(err.Error())
	}
	ask := transcriber
	ask.Fits = compatible.Speaking(job.Text(config.STTLanguage, ""))
	return compatible.Hearing(ctx, job, c, client, ask)
}

// voiced resolves OpenAI speech for a client calling the service itself, naming only a model and voice the service has proven: an
// unproven pair is spoken once with a short phrase, the stream closed as soon as the service accepts it.
func voiced(ctx context.Context, job *speech.Job) speech.Route {
	c, client, err := speaker(job)
	if err != nil {
		return speech.Relay(err.Error())
	}
	pick := func(model string) (string, bool) {
		return c.Voice(ctx, job, config.TTSVoice, model), job.Text(config.TTSVoice, "") == ""
	}
	say := func(ctx context.Context, model, voice, text string) error {
		body := map[string]any{"model": model, "voice": voice, "input": text}
		for name, value := range extra(job) {
			body[name] = value
		}
		response, err := client.SpeechStream(ctx, body, nil)
		if err != nil {
			return err
		}
		return response.Body.Close()
	}
	model, voice, err := c.Voiced(ctx, job, speechModel, pick, say)
	if err != nil {
		return speech.Relay(err.Error())
	}
	speed, _ := job.Speed(speech.Request{}, config.Speed)
	return compatible.Voicing(c, model, voice, speed, extra(job))
}
