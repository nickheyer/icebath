// Package tools provides text_to_speech, which speaks the model's text into audio files with the profile's voice, for the chat apps to
// deliver as audio.
package tools

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Name of the tool
const Name = "text_to_speech"

// configured is the description's sentence about voice choice when the user picks the voice.
const configured = "Voice and provider are user-configured (built-in providers like edge/openai or custom command providers under tts.providers.<name>), " +
	"not model-selected."

// description is the tool's description up to the audio folder, which the schema appends.
const description = "Convert text to speech audio. Returns a MEDIA: path that the platform delivers as native audio. Compatible providers render as a " +
	"voice bubble on Telegram, and elsewhere audio is sent as a regular attachment. In CLI mode, saves to "

type registrant struct {
	speech *speech.Speech
}

func Register(registry *tools.Registry, sp *speech.Speech) {
	registry.Register(&registrant{speech: sp})
}

func (r *registrant) Tools() []tools.Def {
	return []tools.Def{{
		Name: Name, Toolset: "tts", Title: "Speak", About: "Turn text into speech that you can listen to", Group: "Text to speech",
		Icon: tools.IconRecord, Subject: "text",
		Schema:  schema("the profile's audio cache", nil, 0),
		Dynamic: r.schema,
		Handler: r.speak,
		// Voice readiness is read the way a page reads it, without renewing or probing anything: the tool is listed with every turn and
		// on the tools pages, and speaking renews whatever is due
		Check:     func(env *tools.Env) bool { return r.speech.Reading(env.Config).CanSpeak() },
		Lacks:     func(*tools.Env) string { return "It needs a voice that can speak." },
		Effect:    tools.Mutates,
		Unfocused: true,
		Search:    tools.Listed,
		// The results draw a card of the audio made and hold the MEDIA: tag the chat apps deliver it by, so they are never cut
		Preview: tools.Preview{Whole: true},
		Summary: func(_ map[string]any, content string, length, _ int) string {
			return fmt.Sprintf("[%s] generated audio (%s chars)", Name, strs.Thousands(length)) + tools.SummaryFailure(content)
		},
	}}
}

// job returns a call's speech job: the profile's settings, the session's helper models and the audio's destination surface.
func (r *registrant) job(env *tools.Env) *speech.Job {
	job := r.speech.Job(env.Config)
	if env.Aux != nil {
		job.Aux = env.Aux
	}
	job.Platform = env.Platform
	return job
}

// schema returns the tool's schema. It mentions the audio folder, adds voice picking for a voice that lets the model pick, and states
// the configured voice's per-request character cap when limit is above 0.
func schema(cache string, picker *speech.Picker, limit int) map[string]any {
	text := "The text to convert to speech. Longer input is split into ordered chunks under the configured voice's per-request character cap, " +
		"without silent truncation."
	if limit > 0 {
		text = fmt.Sprintf("The text to convert to speech. The configured voice takes up to %d characters per request. Longer input is split into "+
			"ordered chunks without silent truncation.", limit)
	}
	properties := map[string]any{
		"text": map[string]any{"type": "string", "description": text},
		"output_path": map[string]any{"type": "string", "description": "Optional custom file path to save the audio. Defaults to " + cache +
			"/tts_<timestamp>.mp3"},
		"speed": map[string]any{"type": "number", "description": "Playback speed multiplier. 1.0 = normal, 0.5 = very slow (language learning), 2.0 = fast. " +
			"Range: 0.25-4.0. Overrides the speed from config.yaml."},
		"instructions": map[string]any{"type": "string", "description": "Optional voice-design guidance: tone, emotion, pacing, accent, whispering, impressions " +
			"(e.g. 'Speak in a cheerful, excited whisper'). Forwarded to the OpenAI backend and OpenAI-compatible voice-design servers. " +
			"Silently ignored by backends that don't support it."},
	}
	who := configured
	required := []string{"text"}
	if picker != nil {
		properties["voice_id"] = map[string]any{"type": "string", "description": picker.About}
		properties["find_voices"] = picker.Search
		who = picker.Sentence
		required = []string{}
	}
	return tools.Schema(description+cache+". "+who, required, properties)
}

// schema returns the session's schema. It contains the profile's audio cache and the configured voice's per-request character cap, and
// adds voice picking for a voice that lets the model pick.
func (r *registrant) schema(env *tools.Env) map[string]any {
	job := r.job(env)
	voice := job.Speaker()
	limit := 0
	// A provider name that no voice has speaks under the speech host's own cap, which the generic sentence covers
	if voice.Name == speech.Chosen(env.Config, speechconfig.TTSProvider) {
		limit = job.Limit(voice)
	}
	return schema(fsx.Tilde(job.AudioCache()), voice.Picker, limit)
}

// failure returns the failure text for the model, with its error cut to the error bound.
func failure(message string) string {
	return tools.JSON(map[string]any{"error": tools.BoundError(message), "success": false})
}

func (r *registrant) speak(ctx context.Context, call *tools.Call) string {
	job := r.job(call.Env)
	args := call.Args
	if query, ok := args["find_voices"]; ok && query != nil {
		return r.find(ctx, job, query)
	}
	text, _ := args["text"].(string)
	request := speech.Call{Text: text}
	request.OutputPath, _ = args["output_path"].(string)
	request.Instructions, _ = args["instructions"].(string)
	request.Voice, _ = args["voice_id"].(string)
	if value, ok := args["speed"]; ok && value != nil {
		speed, err := number(value)
		if err != nil {
			return tools.ErrorResult(err)
		}
		request.Speed = &speed
	}
	return job.TextToSpeech(ctx, request).Result()
}

// number returns the model's speed argument from a number, a boolean, or text that parses as a number.
func number(value any) (float64, error) {
	switch v := value.(type) {
	case float64:
		return v, nil
	case int:
		return float64(v), nil
	case int64:
		return float64(v), nil
	case bool:
		if v {
			return 1, nil
		}
		return 0, nil
	case string:
		speed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return 0, fmt.Errorf("%s is not a number", v)
		}
		return speed, nil
	case []any:
		return 0, fmt.Errorf("expected a number, got list")
	case map[string]any:
		return 0, fmt.Errorf("expected a number, got dict")
	}
	return 0, fmt.Errorf("expected a number, got %T", value)
}

// find returns one page of voices for a voice that lets the model pick.
func (r *registrant) find(ctx context.Context, job *speech.Job, query any) string {
	asked, ok := query.(map[string]any)
	if !ok {
		return failure(`find_voices must be an object, e.g. {"query": "orc"}`)
	}
	voice := job.Speaker()
	if voice.Picker == nil {
		return failure("find_voices needs a voice provider with per-call voice selection, such as ElevenLabs or an extension voice that lists its " +
			"voices. The user's voice (tts.provider: " + voice.Name + ") is picked by the user.")
	}
	page, err := voice.Picker.Find(ctx, job, asked)
	if err != nil {
		return failure(err.Error())
	}
	return tools.JSON(page)
}

// Groups returns the speech tool's group, with its options in the voice area.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: "Text to speech", Area: speechconfig.Voice, Order: 100}}
}
