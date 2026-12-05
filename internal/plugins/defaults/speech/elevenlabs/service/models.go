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

// conversion is the kind of an ElevenLabs model that changes one voice into another and does not speak text.
const conversion = "conversion"

// label is the service name that unexpected listing replies are logged under.
const label = "ElevenLabs"

// speaks reports whether a listed model speaks text.
func speaks(row speech.Row) bool { return row.Kind == speech.KindSpeech }

// reply sends a GET request with the key to the ElevenLabs API address and returns its JSON reply. A refusal is a *speech.StatusError.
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

// models is the list of the models ElevenLabs offers on the account, read from its models endpoint: each with its text cap per request,
// its languages, its description and its rates.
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

// voices is the list of the account's own voices, in the order ElevenLabs gives them.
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

// lookup is a one-voice list read by voice id, for a voice missing from the account's list, such as a library voice. A voice that
// ElevenLabs does not describe is kept as a row with only its id, so ElevenLabs is not asked again until the list expires.
func lookup(job *speech.Job, id string) speech.List {
	return speech.List{Service: config.Name, Name: "voice", Source: []string{base(job), key(job), id},
		Read: func(ctx context.Context) ([]speech.Row, error) {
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

// voiceRow returns a voice's row from ElevenLabs' description: its traits, its verified languages and its recommended models.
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

// transcription is the list of transcription models that ElevenLabs accepts. ElevenLabs does not publish this list, so it contains the
// models its refusals listed.
func transcription(job *speech.Job) speech.List {
	return speech.List{Service: config.Name, Name: speech.KindTranscription, Source: []string{sttBase(job), key(job)}}
}

// realtimeModels is the list of live transcription models that ElevenLabs accepts, taken from its refusals.
func realtimeModels(job *speech.Job) speech.List {
	return speech.List{Service: config.Name, Name: speech.KindRealtime, Source: []string{sttBase(job), key(job)}}
}

// voice returns a request's voice: the call's pick, otherwise the Voice setting, otherwise the account's first voice.
func voice(ctx context.Context, job *speech.Job, picked string) (string, error) {
	if picked = strings.TrimSpace(picked); picked != "" {
		return picked, nil
	}
	return job.Choose(ctx, config.VoiceID, voices(job), nil, "ElevenLabs voice")
}

// model returns the speech model: the Model setting, otherwise the voice's first recommended model that ElevenLabs lists as a speech
// model, otherwise the first speech model that ElevenLabs lists.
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

// preferred returns the recommended models that ElevenLabs states for the voice. It is empty when ElevenLabs does not state any.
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

// limit returns the per-request character cap for the configured voice and model, from ElevenLabs' model list or from a refusal. It is 0
// when neither states a cap.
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

// learnLimit records the text cap stated in the refusal for a speech request with the model, so the next text is split to fit it.
func learnLimit(job *speech.Job, model string, err error) {
	refusal, ok := speech.Refusal(err)
	if !ok || refusal.Status < 400 || refusal.Status >= 500 || model == "" {
		return
	}
	if chars, stated := refusal.Characters(); stated {
		job.Learn(config.Name, model, func(learned *speech.Row) { learned.Chars = chars })
	}
}

// taught returns the setting's model, otherwise the first model in the list taught by ElevenLabs' refusals. It is empty when there is
// neither.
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

// refusedModel reads the refusal for a request sent with the model. It reports whether the refusal is about the model. When the refusal
// lists the models that ElevenLabs accepts, they are kept as the list, and next is the first listed model other than the model sent.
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
