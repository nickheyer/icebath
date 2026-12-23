package service

import (
	"context"
	"strconv"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/elevenlabs/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
)

// Wire shapes clients speak when they call ElevenLabs directly.
const (
	// wireHearing is a multipart POST of the recording to {base}/speech-to-text with an xi-api-key header.
	wireHearing = "elevenlabs-stt"
	// wireSpeech is a JSON POST of the text to {base}/text-to-speech/{voice} with an xi-api-key header, answered with audio.
	wireSpeech = "elevenlabs-tts"
)

// direct resolves ElevenLabs speech to text for a client calling the service itself.
func direct(_ context.Context, job *speech.Job) speech.Route {
	apiKey := key(job)
	if apiKey == "" {
		return speech.Relay("ElevenLabs needs an API key.")
	}
	return speech.Route{Direct: true, Wire: wireHearing, BaseURL: sttBase(job), Key: apiKey, Model: taught(job, config.STTModelID, transcription(job)),
		Language: job.Text(config.LanguageCode, ""), Timeout: 120 * time.Second,
		Extra: map[string]string{"tag_audio_events": strconv.FormatBool(job.Config.GetBool(config.TagAudioEvents)),
			"diarize": strconv.FormatBool(job.Config.GetBool(config.Diarize))}}
}

// voiced resolves ElevenLabs text to speech for a client calling the service itself.
func voiced(ctx context.Context, job *speech.Job) speech.Route {
	apiKey := key(job)
	if apiKey == "" {
		return speech.Relay("ElevenLabs needs an API key.")
	}
	voiceID, err := voice(ctx, job, "")
	if err != nil {
		return speech.Relay(err.Error())
	}
	chosen := job.Text(config.ModelID, "")
	if chosen == "" {
		if chosen, err = model(ctx, job, voiceID); err != nil {
			return speech.Relay(err.Error())
		}
	}
	return speech.Route{Direct: true, Wire: wireSpeech, BaseURL: base(job) + "/v1", Key: apiKey, Model: chosen, Voice: voiceID}
}
