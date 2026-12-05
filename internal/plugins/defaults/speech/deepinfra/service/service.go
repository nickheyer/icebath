// Speech and transcription models that DeepInfra hosts behind its OpenAI compatible API, read from its live listing unless one is set
package service

import (
	"context"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/deepinfra/config"
	openaiservice "github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/openai/service"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
)

// Model choices for DeepInfra speech and transcription.
var (
	speechModel = openaiservice.Ask{Setting: config.TTSModel, Kind: speech.KindSpeech, What: "speech model"}
	transcriber = openaiservice.Ask{Setting: config.STTModel, Kind: speech.KindTranscription, What: "transcription model"}
)

func Register(registry *speech.Registry) {
	setup := speech.Setup{Keys: []string{config.KeyEnv}, SignIn: config.Name, Link: config.Link, Badge: "paid"}
	registry.Register(speech.Services{
		Speakers: []speech.Voice{{
			Name: config.Name, Title: "DeepInfra TTS", About: "Open voice models, needs a DeepInfra API key",
			Ready:      func(job *speech.Job) bool { return key(job) != "" },
			Limit:      limit,
			Synthesize: synthesize,
			Setup:      setup,
			Choices: []speech.Choices{
				speech.Offered(config.TTSModel, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
					return catalog(job, config.TTSBaseURL).Offer(ctx, job, speech.KindSpeech)
				}, nil),
				speech.Offered(config.Voice, voices, nil),
			},
		}},
		Recognizing: []speech.Recognizer{{
			Name: config.Name, Title: "DeepInfra", About: "Open speech to text models, needs a DeepInfra API key", Cloud: true, Rank: 8,
			Detected: "DeepInfra API", Warning: "STT provider 'deepinfra' configured but " + config.KeyEnv + " not set",
			Missing: func(_ context.Context, job *speech.Job) string {
				if key(job) == "" {
					return "DeepInfra needs an API key. Set " + config.KeyEnv + " in your keys file."
				}
				return ""
			},
			Model: func(job *speech.Job, model string) string {
				if model = strings.TrimSpace(model); model != "" {
					return model
				}
				chosen, _ := catalog(job, config.STTBaseURL).Choose(job.Context(), job, transcriber)
				return chosen
			},
			Limit: func(ctx context.Context, job *speech.Job, model string) speech.Limit {
				return speech.Limit{Prompt: published(ctx, job, config.STTBaseURL, model).Prompt}
			},
			Transcribe: transcribe,
			Setup:      setup,
			Choices: []speech.Choices{speech.Offered(config.STTModel, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
				return catalog(job, config.STTBaseURL).Offer(ctx, job, speech.KindTranscription)
			}, nil)},
		}},
	})
}

func key(job *speech.Job) string { return job.Key(config.KeyEnv, config.Name) }

// base returns a surface's Address setting without its trailing slash.
func base(job *speech.Job, setting string) string {
	return strings.TrimRight(job.Text(setting, ""), "/")
}

// root returns the DeepInfra API address on the host in a surface's address. Model pages and voices are served there.
func root(job *speech.Job, setting string) string {
	parsed, err := url.Parse(base(job, setting))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return base(job, setting)
	}
	return parsed.Scheme + "://" + parsed.Host
}

// headers returns the headers for reading DeepInfra's API, with the key when one is set.
func headers(job *speech.Job) map[string]string {
	out := map[string]string{"Accept": "application/json"}
	if apiKey := key(job); apiKey != "" {
		out["Authorization"] = "Bearer " + apiKey
	}
	return out
}

// catalog returns DeepInfra's model listing at a surface's address, in DeepInfra's own order. Each model's metadata tags state its kind,
// so only the models tagged for a kind are offered for it.
func catalog(job *speech.Job, setting string) openaiservice.Catalog {
	return openaiservice.Catalog{Service: config.Name, Base: base(job, setting), Key: key(job), Query: "?filter=true&sort_by=icebath", Stated: true,
		Read: func(item map[string]any, row *speech.Row) {
			metadata, _ := item["metadata"].(map[string]any)
			row.About = listing.Text(metadata["description"])
			if window := listing.Whole(metadata["context_length"]); window > 0 && row.Window == 0 {
				row.Window = int(window)
			}
			tags := listing.Texts(metadata["tags"])
			for _, tag := range []struct{ tag, kind string }{{"tts", speech.KindSpeech}, {"stt", speech.KindTranscription}, {"chat", "chat"},
				{"embed", "embedding"}, {"image-gen", "image"}, {"video-gen", "video"}} {
				if slices.Contains(tags, tag.tag) {
					row.Kind = tag.kind
					break
				}
			}
		}}
}

// pages lists the request schema that DeepInfra publishes for one model at {root}/models/{model}.
func pages(job *speech.Job, setting, model string) speech.List {
	address := root(job, setting) + "/models/" + escaped(model)
	return speech.List{Service: config.Name, Name: "schema " + model, Source: []string{address}, Read: func(ctx context.Context) ([]speech.Row, error) {
		reply, err := listing.Get(ctx, job.Config.Getenv, address, headers(job))
		if err != nil {
			return nil, err
		}
		page, _ := reply.(map[string]any)
		schema, _ := page["in_schema"].(map[string]any)
		if schema == nil {
			return nil, listing.Unexpected(config.Name, address, reply)
		}
		return []speech.Row{schemaRow(model, page, schema)}, nil
	}}
}

// escaped returns a model id with each part of its path escaped.
func escaped(model string) string {
	parts := strings.Split(model, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// published returns the facts on DeepInfra's model page for the model, or an empty row when the page can't be read.
func published(ctx context.Context, job *speech.Job, setting, model string) speech.Row {
	if model == "" {
		return speech.Row{}
	}
	rows, _ := job.Rows(ctx, pages(job, setting, model), false)
	row, _ := speech.Find(rows, model)
	return row
}

// schemaRow reads a model page's request schema: the text limit, the voices and the default voice, the languages and the prompt limit.
func schemaRow(model string, page, schema map[string]any) speech.Row {
	row := speech.Row{}
	row.ID = model
	switch strings.ToLower(listing.Text(page["type"])) {
	case "text-to-speech":
		row.Kind = speech.KindSpeech
	case "automatic-speech-recognition", "speech-to-text":
		row.Kind = speech.KindTranscription
	}
	if deprecated, ok := page["deprecated"]; ok && deprecated != nil && deprecated != false {
		row.Deprecated = true
	}
	row.About = listing.Text(page["description"])
	properties, _ := schema["properties"].(map[string]any)
	definitions, _ := schema["definitions"].(map[string]any)
	if definitions == nil {
		definitions, _ = schema["$defs"].(map[string]any)
	}
	property := func(name string) map[string]any {
		found, _ := properties[name].(map[string]any)
		return found
	}
	for _, name := range append(listing.Texts(schema["required"]), "text", "input") {
		if field := property(name); field != nil && listing.Text(field["type"]) == "string" && listing.Whole(field["maxLength"]) > 0 {
			row.Chars = int(listing.Whole(field["maxLength"]))
			break
		}
	}
	for _, name := range []string{"initial_prompt", "prompt"} {
		if field := property(name); field != nil && listing.Whole(field["maxLength"]) > 0 {
			row.Prompt = int(listing.Whole(field["maxLength"]))
			break
		}
	}
	if field := property("language"); field != nil {
		row.Languages = enumOf(field, definitions)
	}
	if name := voiceField(properties); name != "" {
		field := property(name)
		row.Voices = enumOf(field, definitions)
		if len(row.Voices) > 0 {
			row.Fields = map[string][]string{"voice": row.Voices}
		}
		voice := listing.Text(field["default"])
		if listed := listing.Texts(field["default"]); voice == "" && len(listed) > 0 {
			voice = listed[0]
		}
		if voice == "" {
			voice = listing.Text(resolved(field, definitions)["default"])
		}
		if voice != "" {
			row.Extra = map[string]any{"voice": voice}
		}
	}
	return row
}

// voiceField returns the schema's voice property: voice, voice_id, then any other property with voice in its name, in name order. It is
// empty when the schema does not have a voice property.
func voiceField(properties map[string]any) string {
	for _, name := range []string{"voice", "voice_id"} {
		if _, ok := properties[name]; ok {
			return name
		}
	}
	var names []string
	for name := range properties {
		if strings.Contains(strings.ToLower(name), "voice") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) > 0 {
		return names[0]
	}
	return ""
}

// resolved returns the schema a reference points to within the definitions, otherwise the field itself.
func resolved(field, definitions map[string]any) map[string]any {
	ref := listing.Text(field["$ref"])
	if ref == "" {
		return field
	}
	target, _ := definitions[ref[strings.LastIndex(ref, "/")+1:]].(map[string]any)
	if target == nil {
		return field
	}
	return target
}

// enumOf returns a schema field's listed values: its own enum, its referenced enum, its items' enum, or the first enum in its
// alternatives.
func enumOf(field, definitions map[string]any) []string {
	if field == nil {
		return nil
	}
	if values := listing.Texts(resolved(field, definitions)["enum"]); len(values) > 0 {
		return values
	}
	if items, ok := field["items"].(map[string]any); ok {
		if values := enumOf(items, definitions); len(values) > 0 {
			return values
		}
	}
	for _, key := range []string{"allOf", "anyOf", "oneOf"} {
		alternatives, _ := field[key].([]any)
		for _, alternative := range alternatives {
			if option, ok := alternative.(map[string]any); ok {
				if values := enumOf(option, definitions); len(values) > 0 {
					return values
				}
			}
		}
	}
	return nil
}

// accountVoices lists the voices that the account created, at {root}/v1/voices.
func accountVoices(job *speech.Job) speech.List {
	address := root(job, config.TTSBaseURL) + "/v1/voices"
	return speech.List{Service: config.Name, Name: "account voices", Source: []string{address, key(job)}, Fresh: time.Hour,
		Read: func(ctx context.Context) ([]speech.Row, error) {
			reply, err := listing.Get(ctx, job.Config.Getenv, address, headers(job))
			if err != nil {
				return nil, err
			}
			object, _ := reply.(map[string]any)
			items, ok := object["voices"].([]any)
			if !ok {
				return nil, listing.Unexpected(config.Name, address, reply)
			}
			var rows []speech.Row
			for _, raw := range items {
				item, _ := raw.(map[string]any)
				row := speech.Row{About: listing.Text(item["description"])}
				row.ID, row.Title, row.Kind = listing.Text(item["voice_id"]), listing.Text(item["name"]), speech.KindVoice
				if row.ID != "" {
					rows = append(rows, row)
				}
			}
			return rows, nil
		}}
}

// voices returns the current speech model's voices: the voices on its model page, the account's own voices, and the voices that refusals
// listed.
func voices(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
	c := catalog(job, config.TTSBaseURL)
	model, err := c.Choose(ctx, job, speechModel)
	if err != nil {
		return nil, err
	}
	var rows []speech.Row
	for _, voice := range published(ctx, job, config.TTSBaseURL, model).Voices {
		row := speech.Row{}
		row.ID, row.Kind = voice, speech.KindVoice
		rows = append(rows, row)
	}
	var failure error
	if key(job) != "" {
		own, err := job.Rows(ctx, accountVoices(job), false)
		rows, failure = append(rows, own...), err
	}
	taught, _ := job.Rows(ctx, c.Voices(model), false)
	rows = append(rows, taught...)
	if len(rows) == 0 {
		if failure != nil {
			return nil, failure
		}
		return nil, listing.ErrNone
	}
	return rows, nil
}

// voice returns the voice to speak with, and whether the user left the choice to icebath: the setting's voice, otherwise the model page's
// default voice, otherwise the page's first voice, otherwise the first voice that a refusal listed, otherwise an empty voice.
func voice(ctx context.Context, job *speech.Job, c openaiservice.Catalog, model string) (string, bool) {
	if set := job.Text(config.Voice, ""); set != "" {
		return set, false
	}
	page := published(ctx, job, config.TTSBaseURL, model)
	if stated := listing.Text(page.Extra["voice"]); stated != "" {
		return stated, true
	}
	if len(page.Voices) > 0 {
		return page.Voices[0], true
	}
	return c.Voice(ctx, job, config.Voice, model), true
}

// limit returns the per-request text limit for the current speech model: the limit that a refusal taught, otherwise the model page's limit.
func limit(job *speech.Job) int {
	ctx := job.Context()
	c := catalog(job, config.TTSBaseURL)
	model, err := c.Choose(ctx, job, speechModel)
	if err != nil {
		return 0
	}
	if learned := job.Learned(c.Site(), model).Chars; learned > 0 {
		return learned
	}
	return published(ctx, job, config.TTSBaseURL, model).Chars
}

func synthesize(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
	apiKey := key(job)
	if apiKey == "" {
		return "", speech.Misconfigured("DeepInfra needs an API key. Give it one in Settings › Voice › Text to speech › DeepInfra TTS, which keeps it in " +
			"your keys file as " + config.KeyEnv + ".")
	}
	c := catalog(job, config.TTSBaseURL)
	client := speech.SpeechClient(job.Config.Getenv, apiKey, base(job, config.TTSBaseURL))
	speed, _ := job.Speed(request, config.Speed)
	_, err := c.Attempt(ctx, job, speechModel, func(model string) error {
		chosen, left := voice(ctx, job, c, model)
		return c.Speak(ctx, job, model, chosen, left, request.Text, request.Path, func(ctx context.Context, voice, text, path string) error {
			body := map[string]any{"model": model, "input": text, "response_format": speech.ResponseFormat(path)}
			if voice != "" {
				body["voice"] = voice
			}
			if speed != 1 {
				body["speed"] = max(0.25, min(4, speed))
			}
			for name, value := range openaiservice.Extra(job) {
				body[name] = value
			}
			return client.Speech(ctx, body, nil, path)
		})
	})
	return request.Path, err
}

func transcribe(ctx context.Context, job *speech.Job, path string, hints speech.Hints) speech.Transcript {
	r := speech.Recognizer{Name: config.Name}
	apiKey := key(job)
	if apiKey == "" {
		return r.Failure(config.KeyEnv + " not set")
	}
	client, err := openaiservice.Client(job, apiKey, base(job, config.STTBaseURL))
	if err != nil {
		return r.Failure(err.Error())
	}
	c := catalog(job, config.STTBaseURL)
	ask := transcriber
	ask.Start, ask.Fits = hints.Model, openaiservice.Speaking(hints.Language)
	model, err := c.Transcriber(ctx, job, client, ask)
	if err != nil {
		return r.Failure(err.Error())
	}
	t := job.OpenAITranscribe(ctx, r, client, path, model, hints, config.Name, c.Taught(speech.KindTranscription))
	if t.Success {
		c.Worked(job, speech.KindTranscription, model)
	}
	return t
}
