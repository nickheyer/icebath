// ElevenLabs voices, which the model may search and pick per call, and ElevenLabs speech to text
package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/elevenlabs/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// deadline is the time limit for a speech request, the same as in ElevenLabs' SDK.
const deadline = 240 * time.Second

func Register(registry *speech.Registry) {
	setup := speech.Setup{Keys: []string{config.KeyEnv}, Link: config.KeysLink, Badge: "paid"}
	ready := func(job *speech.Job) bool { return key(job) != "" }
	listed := func(list func(job *speech.Job) speech.List) func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
		return func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
			return job.Rows(ctx, list(job), false)
		}
	}
	registry.Register(speech.Services{
		Speakers: []speech.Voice{{
			Name: config.Name, Title: "ElevenLabs", About: "The most lifelike voices, needs an ElevenLabs API key",
			Ready:      ready,
			Limit:      limit,
			Synthesize: synthesize,
			Stream:     &speech.Stream{Rank: 1, Ready: ready, Open: stream},
			Opus:       speech.NativeOpus,
			Picker: &speech.Picker{
				Sentence: "The provider is user-configured (ElevenLabs). Pick a voice per call with voice_id, found with find_voices (one character per voice, " +
					"e.g. for game NPCs).",
				About:  "ElevenLabs voice for this audio (a voice_id from find_voices). Omit to use the user's configured voice.",
				Search: searchSchema(),
				// ElevenLabs itself judges a voice id: a library voice is usable without being in any list the account reads
				Valid: func(string) error { return nil },
				Find:  find,
			},
			Setup: setup,
			Choices: []speech.Choices{{Setting: config.VoiceID, List: listVoices},
				speech.Offered(config.ModelID, listed(models), speaks),
				speech.Offered(config.StreamingModelID, listed(models), speaks)},
		}},
		Recognizing: []speech.Recognizer{{
			Name: config.Name, Title: "ElevenLabs speech to text", About: "Tells speakers apart and marks sounds, needs an API key", Cloud: true, Rank: 7,
			Detected: "ElevenLabs speech to text API", Warning: "STT provider 'elevenlabs' configured but " + config.KeyEnv + " not set",
			Missing: func(_ context.Context, job *speech.Job) string {
				if key(job) == "" {
					return "ElevenLabs needs an API key. Set " + config.KeyEnv + " in your keys file."
				}
				return ""
			},
			Model: func(job *speech.Job, model string) string {
				return strs.Filled(model, taught(job, config.STTModelID, transcription(job)))
			},
			Language:   func(job *speech.Job) string { return job.Text(config.LanguageCode, "") },
			Limit:      func(context.Context, *speech.Job, string) speech.Limit { return speech.Limit{Bytes: 5<<30 - 1} },
			Transcribe: transcribe,
			Live:       live,
			Setup:      setup,
			Choices: []speech.Choices{speech.Offered(config.STTModelID, listed(transcription), nil),
				speech.Offered(config.RealtimeModelID, listed(realtimeModels), nil)},
		}},
	})
}

func key(job *speech.Job) string { return job.Key(config.KeyEnv) }

func base(job *speech.Job) string {
	return strings.TrimRight(job.Text(config.TTSBaseURL, config.DefaultBase), "/")
}

// post sends a speech request with the key through the profile's proxy, and returns the open reply so its audio can be read while it
// arrives. A refusal is a *speech.StatusError with ElevenLabs' message.
func post(ctx context.Context, job *speech.Job, voice, format, model, text string) (*http.Response, error) {
	address := base(job) + "/v1/text-to-speech/" + url.PathEscape(voice) + "?output_format=" + url.QueryEscape(format)
	payload, err := json.Marshal(map[string]any{"text": text, "model_id": model})
	if err != nil {
		return nil, err
	}
	bounded, cancel := context.WithTimeout(ctx, deadline)
	request, err := http.NewRequestWithContext(bounded, http.MethodPost, address, bytes.NewReader(payload))
	if err != nil {
		cancel()
		return nil, err
	}
	request.Header.Set("xi-api-key", key(job))
	request.Header.Set("Content-Type", "application/json")
	response, err := httpx.Client(job.Config.Getenv, deadline).Do(request)
	if err != nil {
		cancel()
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		defer cancel()
		if err := speech.Failed(response); err != nil {
			return nil, err
		}
		response.Body.Close()
		return nil, fmt.Errorf("ElevenLabs answered the speech request with HTTP %d", response.StatusCode)
	}
	response.Body = cancelling{ReadCloser: response.Body, cancel: cancel}
	return response, nil
}

type cancelling struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cancelling) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// speak sends a speech request with the call's voice, otherwise the configured voice, and with the setting's model, otherwise the model
// chosen for the voice. A text cap stated in a refusal is kept for the model.
func speak(ctx context.Context, job *speech.Job, picked, setting, format, text string) (*http.Response, error) {
	voiceID, err := voice(ctx, job, picked)
	if err != nil {
		return nil, err
	}
	chosen := job.Text(setting, "")
	if chosen == "" {
		if chosen, err = model(ctx, job, voiceID); err != nil {
			return nil, err
		}
	}
	response, err := post(ctx, job, voiceID, format, chosen, text)
	if err != nil {
		learnLimit(job, chosen, err)
	}
	return response, err
}

// synthesize writes Opus at 48 kHz for an .ogg path, otherwise MP3 at 44.1 kHz.
func synthesize(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
	if key(job) == "" {
		return "", speech.Misconfigured(config.KeyEnv + " is not set. Get an API key at " + config.Link)
	}
	format := "mp3_44100_128"
	if strings.HasSuffix(request.Path, ".ogg") {
		format = "opus_48000_64"
	}
	response, err := speak(ctx, job, request.Voice, config.ModelID, format, request.Text)
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	f, err := os.Create(request.Path)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(f, response.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return request.Path, err
}

// stream returns a sentence as PCM at 24 kHz, spoken by the streaming model.
func stream(ctx context.Context, job *speech.Job, text string) (*speech.PCM, error) {
	response, err := speak(ctx, job, "", config.StreamingModelID, "pcm_24000", text)
	if err != nil {
		return nil, err
	}
	return &speech.PCM{Rate: 24000, Chunks: speech.Chunks(response.Body, 1024, true)}, nil
}

func sttBase(job *speech.Job) string {
	return strings.TrimRight(job.Text(config.STTBaseURL, config.DefaultSTTBase), "/")
}

// detail returns a reply's error detail: the message in its detail or error object, otherwise the field's text.
func detail(body map[string]any) string {
	value := body["detail"]
	if !speech.Held(value) {
		value = body["error"]
	}
	if object, ok := value.(map[string]any); ok {
		if message := object["message"]; speech.Held(message) {
			return speech.Text(message)
		}
		return speech.Text(object)
	}
	if !speech.Held(value) {
		return ""
	}
	return speech.Text(value)
}

// transcribe sends the recording with the hinted model, and without a model field when no model is hinted. When a refusal about the
// model lists the models that ElevenLabs accepts, the model list keeps them, and the recording is sent again with the first listed model.
func transcribe(ctx context.Context, job *speech.Job, path string, hints speech.Hints) speech.Transcript {
	r := speech.Recognizer{Name: config.Name}
	if hints.Prompt != "" {
		speech.PromptIgnored("STT provider 'elevenlabs'")
	}
	apiKey := key(job)
	if apiKey == "" {
		return r.Failure(config.KeyEnv + " not set")
	}
	model := hints.Model
	for attempt := 0; ; attempt++ {
		var parts []speech.Part
		if model != "" {
			parts = append(parts, speech.Part{Name: "model_id", Value: model})
		}
		parts = append(parts, speech.Part{Name: "tag_audio_events", Value: strconv.FormatBool(job.Config.GetBool(config.TagAudioEvents))},
			speech.Part{Name: "diarize", Value: strconv.FormatBool(job.Config.GetBool(config.Diarize))})
		if hints.Language != "" {
			parts = append(parts, speech.Part{Name: "language_code", Value: hints.Language})
		}
		parts = append(parts, speech.Part{Name: "file", File: path})
		response, err := speech.Upload(ctx, job.Config.Getenv, sttBase(job)+"/speech-to-text", parts, map[string]string{"xi-api-key": apiKey}, 120*time.Second)
		if err == nil && response.StatusCode >= 400 && response.StatusCode < 500 {
			raw, readErr := speech.Body(response, "ElevenLabs STT", 0)
			if readErr != nil {
				return r.CloudFailure(readErr, path, "ElevenLabs STT transcription", "")
			}
			refusal := listing.Read(response.StatusCode, string(raw))
			next, about := refusedModel(job, refusal, transcription(job), speech.KindTranscription, model)
			switch {
			case about && next != "" && attempt == 0:
				log.Info().Msgf("ElevenLabs refused the transcription model %q and listed the accepted models, so the recording is sent again with %s",
					model, next)
				model = next
				continue
			case about:
				return r.Failure(fmt.Sprintf("The recording was not transcribed because ElevenLabs refused the model (HTTP %d): %s. Set Model (%s) "+
					"to a model ElevenLabs accepts.", response.StatusCode, refusal.Message, config.STTModelID))
			}
			response.Body = io.NopCloser(bytes.NewReader(raw))
		}
		transcript, _ := r.Replied(response, err, path, "ElevenLabs STT", detail, func(body map[string]any) (string, error) { return speech.TranscriptOf(body) })
		if transcript.Success {
			log.Info().Msgf("Transcribed %s via ElevenLabs speech to text (%s, %d chars)", filepath.Base(path), strs.Filled(model, "model not set"),
				utf8.RuneCountInString(transcript.Text))
		}
		return transcript
	}
}
