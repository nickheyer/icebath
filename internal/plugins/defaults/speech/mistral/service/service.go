// Package service implements Mistral text-to-speech and transcription using models and voices from the Mistral API.
package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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

	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/mistral/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/compatible"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// deadline is the timeout for a single Mistral API request.
const deadline = 120 * time.Second

// pagesRead limits pagination when listing Mistral voices.
const pagesRead = 100

func Register(registry *speech.Registry) {
	setup := speech.Setup{Keys: []string{config.KeyEnv}, Link: config.Link, Badge: "paid"}
	registry.Register(speech.Services{
		Speakers: []speech.Voice{{
			Name: config.Name, Title: "Mistral TTS", About: "Multilingual voices, requires a Mistral API key", Label: "Mistral TTS",
			Ready:      func(job *speech.Job) bool { return key(job) != "" },
			Limit:      limit,
			Synthesize: synthesize,
			Opus:       speech.NativeOpus,
			Setup:      setup,
			Choices: []speech.Choices{
				speech.Offered(config.VoiceID, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
					return job.Rows(ctx, voices(job), false)
				}, nil),
				speech.Offered(config.TTSModel, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
					return job.Rows(ctx, modelList(job, ttsBase(job)), false)
				}, kind(speech.KindSpeech, "")),
			},
		}},
		Recognizing: []speech.Recognizer{{
			Name: config.Name, Title: "Mistral", About: "Multilingual speech-to-text, requires a Mistral API key", Cloud: true, Rank: 5,
			Detected: "Mistral API", Warning: "STT provider 'mistral' configured but " + config.KeyEnv + " not set",
			Missing: func(_ context.Context, job *speech.Job) string {
				if key(job) == "" {
					return "Mistral requires an API key. Set " + config.KeyEnv + " in your keys file."
				}
				return ""
			},
			Model: func(job *speech.Job, model string) string {
				if model = strings.TrimSpace(model); model != "" {
					return model
				}
				chosen, _ := job.Choose(job.Context(), config.STTModel, modelList(job, config.DefaultBase), kind(speech.KindTranscription, ""),
					"transcription model")
				return chosen
			},
			Language:   func(job *speech.Job) string { return job.Text(config.STTLanguage, "") },
			Transcribe: transcribe,
			Direct:     direct,
			Setup:      setup,
			Choices: []speech.Choices{speech.Offered(config.STTModel, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
				return job.Rows(ctx, modelList(job, config.DefaultBase), false)
			}, kind(speech.KindTranscription, ""))},
		}},
	})
}

func key(job *speech.Job) string { return job.Key(config.KeyEnv) }

// ttsBase returns the configured Mistral speech API base URL.
func ttsBase(job *speech.Job) string {
	return strings.TrimRight(job.Text(config.TTSBaseURL, config.DefaultBase), "/")
}

// kind returns a filter matching model rows of the given kind and language.
func kind(want, language string) func(speech.Row) bool {
	return func(row speech.Row) bool { return row.Kind == want && row.Speaks(language) }
}

// read sends an authenticated GET request to the Mistral API and decodes the JSON response.
func read(ctx context.Context, job *speech.Job, address string) (any, error) {
	if key(job) == "" {
		return nil, speech.Misconfigured("Mistral requires an API key to list models and voices. Set " + config.KeyEnv + " in your keys file.")
	}
	return listing.Get(ctx, job.Config.Getenv, address, map[string]string{"Authorization": "Bearer " + key(job), "Accept": "application/json"})
}

// modelList queries GET {base}/v1/models and returns audio models for speech and transcription along with supported languages.
func modelList(job *speech.Job, base string) speech.List {
	address := base + "/v1/models"
	return speech.List{Service: config.Name, Name: "models", Source: []string{address, key(job)}, Read: func(ctx context.Context) ([]speech.Row, error) {
		reply, err := read(ctx, job, address)
		if err != nil {
			return nil, err
		}
		object, _ := reply.(map[string]any)
		items, ok := object["data"].([]any)
		if !ok {
			return nil, listing.Unexpected(config.Name, address, reply)
		}
		var rows []speech.Row
		for _, raw := range items {
			item, _ := raw.(map[string]any)
			if item == nil {
				continue
			}
			facts, ok := models.Listed(item)
			if !ok {
				continue
			}
			capabilities, _ := item["capabilities"].(map[string]any)
			heard, _ := item["audio_transcription_capabilities"].(map[string]any)
			for _, served := range []struct{ flag, kind string }{{"audio_speech", speech.KindSpeech}, {"audio_transcription", speech.KindTranscription}} {
				if on, _ := capabilities[served.flag].(bool); !on {
					continue
				}
				row := speech.Row{Facts: facts, About: listing.Text(item["description"])}
				row.Kind = served.kind
				if served.kind == speech.KindTranscription {
					row.Languages = listing.Texts(heard["languages"])
				}
				rows = append(rows, row)
			}
		}
		return rows, nil
	}}
}

// voices paginates through GET {base}/v2/audio/voices to list preset and custom voices for the account.
func voices(job *speech.Job) speech.List {
	address := ttsBase(job) + "/v2/audio/voices"
	return speech.List{Service: config.Name, Name: "voices", Source: []string{address, key(job)}, Fresh: 6 * time.Hour,
		Read: func(ctx context.Context) ([]speech.Row, error) {
			var rows []speech.Row
			token := ""
			for range pagesRead {
				query := url.Values{"page_size": {"100"}, "type": {"all"}}
				if token != "" {
					query.Set("page_token", token)
				}
				reply, err := read(ctx, job, address+"?"+query.Encode())
				if err != nil {
					return nil, err
				}
				object, _ := reply.(map[string]any)
				items, ok := object["data"].([]any)
				if !ok {
					return nil, listing.Unexpected(config.Name, address, reply)
				}
				for _, raw := range items {
					item, _ := raw.(map[string]any)
					row := speech.Row{Languages: listing.Texts(item["languages"]), Gender: listing.Text(item["gender"]),
						About: listing.Text(item["description"]), Styles: listing.Texts(item["tags"])}
					row.ID, row.Title, row.Kind = listing.Text(item["id"]), listing.Text(item["name"]), speech.KindVoice
					if row.ID != "" {
						rows = append(rows, row)
					}
				}
				if token = listing.Text(object["next_page_token"]); token == "" {
					break
				}
			}
			return rows, nil
		}}
}

// catalog returns the refusal catalog for Mistral TTS at the current base URL.
func catalog(job *speech.Job) compatible.Catalog {
	return compatible.Catalog{Service: config.Name, Base: ttsBase(job)}
}

// limit returns the learned character limit per request for the current speech model, or 0 if none is recorded.
func limit(job *speech.Job) int {
	model, err := job.Choose(job.Context(), config.TTSModel, modelList(job, ttsBase(job)), kind(speech.KindSpeech, ""), "speech model")
	if err != nil {
		return 0
	}
	return job.Learned(catalog(job).Site(), model).Chars
}

// call posts a request to the Mistral API and returns the decoded JSON response or an error with its SDK error class.
func call(ctx context.Context, job *speech.Job, address, apiKey, kind string, body []byte) (map[string]any, string, error) {
	bounded, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	request, err := http.NewRequestWithContext(bounded, http.MethodPost, address, bytes.NewReader(body))
	if err != nil {
		return nil, "SDKError", err
	}
	request.Header.Set("Authorization", "Bearer "+apiKey)
	request.Header.Set("Content-Type", kind)
	request.Header.Set("Accept", "application/json")
	response, err := httpx.Client(job.Config.Getenv, deadline).Do(request)
	if err != nil {
		return nil, "ConnectError", err
	}
	defer response.Body.Close()
	const maxMistralReplyBytes = 64 << 20
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxMistralReplyBytes+1))
	if err != nil {
		return nil, "ReadError", err
	}
	if len(raw) > maxMistralReplyBytes {
		return nil, "ReadError", errors.New("Mistral response exceeds maximum size")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		class := "SDKError"
		if response.StatusCode == http.StatusUnprocessableEntity {
			class = "HTTPValidationError"
		}
		reason := strings.TrimSpace(strings.TrimPrefix(response.Status, strconv.Itoa(response.StatusCode)))
		return nil, class, &speech.StatusError{Status: response.StatusCode, Reason: reason, URL: address, Body: string(raw)}
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, "ResponseValidationError", err
	}
	return out, "", nil
}

func synthesize(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
	apiKey := key(job)
	if apiKey == "" {
		return "", speech.Misconfigured("Mistral requires " + config.KeyEnv + " for speech synthesis. Create a key at " + config.Link)
	}
	model, err := job.Choose(ctx, config.TTSModel, modelList(job, ttsBase(job)), kind(speech.KindSpeech, ""), "speech model")
	if err != nil {
		return "", err
	}
	voice, err := job.Choose(ctx, config.VoiceID, voices(job), nil, "voice")
	if err != nil {
		return "", err
	}
	err = catalog(job).Speak(ctx, job, model, voice, job.Text(config.VoiceID, "") == "", request.Text, request.Path,
		func(ctx context.Context, voice, text, path string) error {
			payload, err := json.Marshal(map[string]any{"model": model, "input": text, "voice_id": voice, "response_format": speech.ResponseFormat(path)})
			if err != nil {
				return err
			}
			reply, class, err := call(ctx, job, ttsBase(job)+"/v1/audio/speech", apiKey, "application/json", payload)
			if err != nil {
				log.Error().Msgf("Mistral TTS failed with %s: %v", class, err)
				return err
			}
			encoded, ok := reply["audio_data"].(string)
			if !ok {
				return errors.New("Mistral TTS failed: response missing audio_data")
			}
			audio, err := speech.Base64Std(encoded)
			if err != nil {
				return err
			}
			return os.WriteFile(path, audio, 0o666)
		})
	return request.Path, err
}

func transcribe(ctx context.Context, job *speech.Job, path string, hints speech.Hints) speech.Transcript {
	r := speech.Recognizer{Name: config.Name}
	apiKey := key(job)
	if apiKey == "" {
		return r.Failure(config.KeyEnv + " not set")
	}
	model := hints.Model
	if model == "" {
		chosen, err := job.Choose(ctx, config.STTModel, modelList(job, config.DefaultBase), kind(speech.KindTranscription, hints.Language),
			"transcription model")
		if err != nil {
			return r.Failure(err.Error())
		}
		model = chosen
	}
	parts := []speech.Part{{Name: "model", Value: model}}
	if hints.Language != "" {
		parts = append(parts, speech.Part{Name: "language", Value: hints.Language})
	}
	if hints.Prompt != "" {
		parts = append(parts, speech.Part{Name: "prompt", Value: hints.Prompt})
	}
	parts = append(parts, speech.Part{Name: "file", File: path})
	form, formKind, err := speech.Form(parts)
	if err != nil {
		return r.CloudFailure(err, path, "Mistral transcription", "")
	}
	reply, class, err := call(ctx, job, config.DefaultBase+"/v1/audio/transcriptions", apiKey, formKind, form)
	if err != nil {
		learned(job, model, err)
		return r.CloudFailure(err, path, "Mistral transcription", class)
	}
	text, err := speech.TranscriptOf(reply)
	if err != nil {
		return r.CloudFailure(err, path, "Mistral transcription", "STTResponseError")
	}
	log.Info().Msgf("Transcribed %s via Mistral API (%s, %d chars)", filepath.Base(path), model, utf8.RuneCountInString(text))
	return r.Heard(text)
}

// learned records upload duration or size limits from a transcription error so future retries can split audio within bounds.
func learned(job *speech.Job, model string, err error) {
	refusal, ok := speech.Refusal(err)
	if !ok || refusal.Status < 400 || refusal.Status >= 500 {
		return
	}
	if seconds, isTime := refusal.Seconds(); isTime {
		job.Learn(config.Name, model, func(learned *speech.Row) { learned.Seconds = seconds })
	} else if size, isSize := refusal.Bytes(); isSize {
		job.Learn(config.Name, model, func(learned *speech.Row) { learned.Bytes = size })
	}
}
