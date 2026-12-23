// Package service implements ElevenLabs text-to-speech, voice search, and speech-to-text.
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

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/elevenlabs/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// deadline matches the ElevenLabs SDK request timeout.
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
				// Accept any safe single-segment voice ID; library voices work without appearing in the account voice list.
				Valid: validVoiceID,
				Find:  find,
			},
			Direct: voiced,
			Setup:  setup,
			Choices: []speech.Choices{{Setting: config.VoiceID, List: listVoices},
				speech.Offered(config.ModelID, listed(models), speaks),
				speech.Offered(config.StreamingModelID, listed(models), speaks)},
		}},
		Recognizing: []speech.Recognizer{{
			Name: config.Name, Title: "ElevenLabs speech to text", About: "Identifies speakers and audio events, needs an API key", Cloud: true, Rank: 7,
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
			Direct:     direct,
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

func validVoiceID(id string) error {
	if id == "" || id == "." || id == ".." || len(id) > 256 || strings.ContainsAny(id, "/\\?#%\r\n\t ") {
		return fmt.Errorf("Invalid ElevenLabs voice_id %q.", id)
	}
	return nil
}

// post sends a streaming TTS request and returns the open HTTP response, or a *speech.StatusError on failure.
func post(ctx context.Context, job *speech.Job, voice, format, model, text string) (*http.Response, error) {
	if err := validVoiceID(voice); err != nil {
		return nil, speech.Misconfigured(err.Error())
	}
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
		return nil, fmt.Errorf("ElevenLabs speech request returned HTTP %d", response.StatusCode)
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

// speak resolves voice and model, sends the TTS request, and caches any character limit from 4xx errors.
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
	n, err := io.Copy(f, io.LimitReader(response.Body, speech.AudioCap+1))
	if err == nil && n > speech.AudioCap {
		err = fmt.Errorf("ElevenLabs audio response exceeds %d bytes.", speech.AudioCap)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(request.Path)
	}
	return request.Path, err
}

// stream opens a 24 kHz PCM audio stream using the configured streaming model.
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

// detail extracts an error message from ElevenLabs' detail or error JSON fields.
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

// transcribe uploads audio to ElevenLabs STT, retrying once with a suggested model if the requested model is rejected.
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
				log.Info().Msgf("ElevenLabs rejected transcription model %q; retrying with suggested model %s",
					model, next)
				model = next
				continue
			case about:
				return r.Failure(fmt.Sprintf("Transcription failed because ElevenLabs rejected the model (HTTP %d): %s. Set Model (%s) "+
					"to a supported model.", response.StatusCode, refusal.Message, config.STTModelID))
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
