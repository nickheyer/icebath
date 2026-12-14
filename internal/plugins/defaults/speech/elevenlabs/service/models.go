package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/elevenlabs/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// conversion identifies voice-conversion models that do not support text-to-speech.
const conversion = "conversion"

// label is the service name used in unexpected-response logs.
const label = "ElevenLabs"

// speaks reports whether a model supports text-to-speech.
func speaks(row speech.Row) bool { return row.Kind == speech.KindSpeech }

// reply performs an authenticated GET request to the ElevenLabs API and decodes the JSON response.
func reply(ctx context.Context, job *speech.Job, address string) (any, error) {
	apiKey := key(job)
	if apiKey == "" {
		return nil, errors.New(config.KeyEnv + " is not set. Get an API key at " + config.Link)
	}
	response, err := speech.Send(ctx, job.Config.Getenv, http.MethodGet, address, nil,
		map[string]string{"xi-api-key": apiKey, "Accept": "application/json"}, searchTimeout)
	if err != nil {
		return nil, err
	}
	if err := speech.Failed(response); err != nil {
		return nil, err
	}
	raw, err := speech.Body(response, label, 0)
	if err != nil {
		return nil, err
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, listing.Unexpected(label, address, string(raw))
	}
	return parsed, nil
}

// models fetches available ElevenLabs models, including character limits, languages, and metadata.
func models(job *speech.Job) speech.List {
	return speech.List{Service: config.Name, Name: "models", Source: []string{base(job), key(job)},
		Read: func(ctx context.Context) ([]speech.Row, error) {
			address := base(job) + "/v1/models"
			got, err := reply(ctx, job, address)
			if err != nil {
				return nil, err
			}
			listed, ok := got.([]any)
			if !ok {
				return nil, listing.Unexpected(label, address, got)
			}
			var rows []speech.Row
			for _, item := range listed {
				model, _ := item.(map[string]any)
				id := listing.Text(model["model_id"])
				if id == "" {
					return nil, listing.Unexpected(label, address, got)
				}
				row := speech.Row{About: strs.Line(listing.Text(model["description"])), Chars: int(listing.Whole(model["maximum_text_length_per_request"]))}
				row.ID, row.Title, row.Kind = id, listing.Text(model["name"]), conversion
				if stated, _ := model["can_do_text_to_speech"].(bool); stated {
					row.Kind = speech.KindSpeech
				}
				for _, raw := range anyList(model["languages"]) {
					language, _ := raw.(map[string]any)
					if code := listing.Text(language["language_id"]); code != "" && !slices.Contains(row.Languages, code) {
						row.Languages = append(row.Languages, code)
					}
				}
				for _, field := range []string{"model_rates", "token_cost_factor", "requires_alpha_access", "can_use_style", "can_use_speaker_boost",
					"serves_pro_voices", "concurrency_group", "can_be_finetuned", "can_do_voice_conversion"} {
					if value, stated := model[field]; stated && value != nil {
						if row.Extra == nil {
							row.Extra = map[string]any{}
						}
						row.Extra[field] = value
					}
				}
				rows = append(rows, row)
			}
			return rows, nil
		}}
}

// voices fetches the account's voices in API order.
func voices(job *speech.Job) speech.List {
	return speech.List{Service: config.Name, Name: "voices", Source: []string{base(job), key(job)},
		Read: func(ctx context.Context) ([]speech.Row, error) {
			address := base(job) + "/v2/voices?" + url.Values{"page_size": {"100"}, "include_total_count": {"false"}}.Encode()
			got, err := reply(ctx, job, address)
			if err != nil {
				return nil, err
			}
			body, _ := got.(map[string]any)
			listed, ok := body["voices"].([]any)
			if !ok {
				return nil, listing.Unexpected(label, address, got)
			}
			var rows []speech.Row
			for _, item := range listed {
				voice, _ := item.(map[string]any)
				row := voiceRow(voice)
				if row.ID == "" {
					return nil, listing.Unexpected(label, address, got)
				}
				rows = append(rows, row)
			}
			return rows, nil
		}}
}

// lookup fetches metadata for a single voice ID (e.g. a library voice), caching an ID-only row on 400/404.
func lookup(job *speech.Job, id string) speech.List {
	return speech.List{Service: config.Name, Name: "voice", Source: []string{base(job), key(job), id},
		Read: func(ctx context.Context) ([]speech.Row, error) {
			if err := validVoiceID(id); err != nil {
				return nil, speech.Misconfigured(err.Error())
			}
			address := base(job) + "/v1/voices/" + url.PathEscape(id)
			got, err := reply(ctx, job, address)
			if failed, ok := errors.AsType[*speech.StatusError](err); ok && (failed.Status == http.StatusNotFound || failed.Status == http.StatusBadRequest) {
				row := speech.Row{}
				row.ID, row.Kind = id, speech.KindVoice
				return []speech.Row{row}, nil
			}
			if err != nil {
				return nil, err
			}
			voice, _ := got.(map[string]any)
			row := voiceRow(voice)
			if row.ID == "" {
				return nil, listing.Unexpected(label, address, got)
			}
			return []speech.Row{row}, nil
		}}
}

// voiceRow converts an ElevenLabs voice JSON object into a speech.Row.
func voiceRow(voice map[string]any) speech.Row {
	labels, _ := voice["labels"].(map[string]any)
	row := speech.Row{About: strs.Line(listing.Text(voice["description"])), Preview: listing.Text(voice["preview_url"]),
		Gender: listing.Text(labels["gender"])}
	row.ID, row.Title, row.Kind = listing.Text(voice["voice_id"]), listing.Text(voice["name"]), speech.KindVoice
	for _, raw := range anyList(voice["verified_languages"]) {
		entry, _ := raw.(map[string]any)
		if code := listing.Text(entry["language"]); code != "" && !slices.Contains(row.Languages, code) {
			row.Languages = append(row.Languages, code)
		}
	}
	if code := listing.Text(labels["language"]); len(row.Languages) == 0 && code != "" {
		row.Languages = []string{code}
	}
	if category := listing.Text(voice["category"]); category != "" {
		row.Styles = []string{category}
	}
	if preferred := listing.Texts(voice["high_quality_base_model_ids"]); len(preferred) > 0 {
		row.Fields = map[string][]string{"model_id": preferred}
	}
	return row
}

func anyList(value any) []any {
	list, _ := value.([]any)
	return list
}

// transcription returns the cached list of transcription models learned from API error responses.
func transcription(job *speech.Job) speech.List {
	return speech.List{Service: config.Name, Name: speech.KindTranscription, Source: []string{sttBase(job), key(job)}}
}

// realtimeModels returns the cached list of live transcription models learned from API error responses.
func realtimeModels(job *speech.Job) speech.List {
	return speech.List{Service: config.Name, Name: speech.KindRealtime, Source: []string{sttBase(job), key(job)}}
}

// voice resolves the voice ID from picked, the Voice setting, or the first account voice.
func voice(ctx context.Context, job *speech.Job, picked string) (string, error) {
	if picked = strings.TrimSpace(picked); picked != "" {
		if err := validVoiceID(picked); err != nil {
			return "", speech.Misconfigured(err.Error())
		}
		return picked, nil
	}
	chosen, err := job.Choose(ctx, config.VoiceID, voices(job), nil, "ElevenLabs voice")
	if err != nil {
		return "", err
	}
	if err := validVoiceID(chosen); err != nil {
		return "", speech.Misconfigured(err.Error())
	}
	return chosen, nil
}

// model resolves the TTS model from the Model setting, the voice's recommended models, or the first TTS model.
func model(ctx context.Context, job *speech.Job, voiceID string) (string, error) {
	if set := job.Text(config.ModelID, ""); set != "" {
		return set, nil
	}
	if voiceID != "" {
		rows, err := job.Rows(ctx, models(job), false)
		for _, id := range preferred(ctx, job, voiceID) {
			row, listed := speech.Find(rows, id)
			if listed && speaks(row) || err != nil {
				return id, nil
			}
		}
	}
	return job.Choose(ctx, config.ModelID, models(job), speaks, "ElevenLabs speech model")
}

// preferred returns the recommended base model IDs for voiceID, or nil if none are listed.
func preferred(ctx context.Context, job *speech.Job, voiceID string) []string {
	if rows, err := job.Rows(ctx, voices(job), false); err == nil {
		if row, ok := speech.Find(rows, voiceID); ok {
			return row.Fields["model_id"]
		}
	}
	rows, err := job.Rows(ctx, lookup(job, voiceID), false)
	if err != nil || len(rows) == 0 {
		return nil
	}
	return rows[0].Fields["model_id"]
}

// limit returns the per-request character limit for the active voice and model, or 0 if unknown.
func limit(job *speech.Job) int {
	ctx := job.Context()
	voiceID, err := voice(ctx, job, "")
	if err != nil {
		voiceID = ""
	}
	chosen, err := model(ctx, job, voiceID)
	if err != nil {
		return 0
	}
	return job.Facts(ctx, models(job), chosen).Chars
}

// learnLimit extracts and caches a character limit from a 4xx API error response.
func learnLimit(job *speech.Job, model string, err error) {
	refusal, ok := speech.Refusal(err)
	if !ok || refusal.Status < 400 || refusal.Status >= 500 || model == "" {
		return
	}
	if chars, stated := refusal.Characters(); stated {
		job.Learn(config.Name, model, func(learned *speech.Row) { learned.Chars = chars })
	}
}

// taught returns the configured setting value or the first learned model ID from list.
func taught(job *speech.Job, setting string, list speech.List) string {
	if value := job.Text(setting, ""); value != "" {
		return value
	}
	rows, _ := job.Rows(job.Context(), list, false)
	if row, ok := speech.First(rows, nil); ok {
		return row.ID
	}
	return ""
}

// refusedModel checks if an error response rejected the model, records accepted models, and returns an alternative model ID.
func refusedModel(job *speech.Job, refusal listing.Refusal, list speech.List, kind, sent string) (next string, about bool) {
	if !refusal.Names("model_id") && !refusal.Names("model") {
		return "", false
	}
	job.Taught(list, kind, refusal.Accepted)
	for _, id := range refusal.Accepted {
		if id != sent {
			return id, true
		}
	}
	return "", true
}
