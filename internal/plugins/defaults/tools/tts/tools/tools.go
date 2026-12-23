// Package tools implements the text_to_speech tool for generating audio files from text.
package tools

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Name is the registered tool name.
const Name = "text_to_speech"

// configured is appended to the tool description when the user configures the voice directly.
const configured = "Voice and provider are user-configured (a built-in service, or a custom command under tts.providers.<name>), " +
	"not model-selected."

// description is the base tool description before appending the audio cache directory.
const description = "Convert text to speech audio. Returns a MEDIA: path that the platform delivers as native audio. Compatible providers render as a " +
	"voice bubble on Telegram, and elsewhere audio is sent as a regular attachment. Without output_path, the audio is saved to "

type registrant struct {
	speech *speech.Speech
	// Terminal host providing the session working directory for relative output paths when commands run locally
	terminal *terminal.Terminal
}

func Register(registry *tools.Registry, sp *speech.Speech, host *terminal.Terminal) {
	registry.Register(&registrant{speech: sp, terminal: host})
}

func (r *registrant) Tools() []tools.Def {
	return []tools.Def{{
		Name: Name, Toolset: "tts", Title: "Speak", About: "Turn text into speech that you can listen to", Group: "Text to speech",
		Icon: tools.IconRecord, Subject: "text",
		Schema:  schema("the profile's audio cache", nil, 0),
		Dynamic: r.schema,
		// Advertised only for voice providers with per-call voice selection, and otherwise the handler returns an explanation.
		Accepts: []string{"voice_id", "find_voices"},
		Handler: r.speak,
		Returns: speakReturns(),
		// Check readiness without network probes or token renewal; speaking refreshes credentials as needed.
		Check:     func(env *tools.Env) bool { return r.speech.Reading(env.Config).CanSpeak() },
		Lacks:     func(*tools.Env) string { return "No configured TTS voice is ready." },
		Effect:    tools.Mutates,
		Unfocused: true,
		Search:    tools.Listed,
		// Keep full results so the UI card and MEDIA: tags are preserved.
		Preview: tools.Preview{Whole: true},
		Summary: func(_ map[string]any, content string, length, _ int) string {
			return fmt.Sprintf("[%s] generated audio (%s chars)", Name, strs.Thousands(length)) + tools.SummaryFailure(content)
		},
		// A clip saved where the model asks can land in a project and replace a file there, so that project is snapshotted first and
		// what the call wrote is attributed to it.
		Shell: r.saving,
		// The output path and the request are checked inside the handler, which reports the start once nothing is left to refuse.
		Starts: true,
	}}
}

// saving reports the target directory for a text_to_speech call with an explicit output_path.
// Clips written to the audio cache or rejected paths do not modify project files, so they return ok=false.
func (r *registrant) saving(call *tools.Call) (string, string, bool) {
	path, refusal := r.placed(call)
	if path == "" || refusal != "" {
		return "", "", false
	}
	given, _ := call.Args["output_path"].(string)
	return "save speech to " + strings.TrimSpace(given), filepath.Dir(fsx.ExpandHome(path)), true
}

// placed resolves output_path for a text_to_speech call: absolute or ~/ paths are kept verbatim, while relative paths join against the
// local session directory (or call.Env.Cwd) without cleaning so downstream path checks still catch "..". Returns ("", "") when no
// output_path was provided, or a refusal when a relative path has no local session folder.
func (r *registrant) placed(call *tools.Call) (string, string) {
	given, _ := call.Args["output_path"].(string)
	if strings.TrimSpace(given) == "" {
		return "", ""
	}
	if filepath.IsAbs(fsx.ExpandHome(given)) {
		return given, ""
	}
	cfg, base := call.Env.Config, ""
	// A folder recorded for commands that run in a container, on another machine or on the user's computer is not a folder here.
	if backend, err := r.terminal.Configured(cfg); err == nil && !backend.Remote && !backend.Container && !backend.Bound {
		if recorded := r.terminal.Folder(cfg, call.SessionID); filepath.IsAbs(recorded) {
			base = recorded
		}
	}
	if base = cmp.Or(base, call.Env.Cwd); base == "" {
		return "", "output_path " + given + " is relative, and this session has no folder to save it in. Use an absolute path."
	}
	return strings.TrimRight(base, `/\`) + string(filepath.Separator) + given, ""
}

// job constructs a speech.Job with profile settings, auxiliary models, and target platform.
func (r *registrant) job(env *tools.Env) *speech.Job {
	job := r.speech.Job(env.Config)
	if env.Aux != nil {
		job.Aux = env.Aux
	}
	job.Platform = env.Platform
	return job
}

// schema builds the tool JSON schema with cache path, optional voice picker fields, and per-request limit.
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

// schema builds the dynamic session schema using the active profile's audio cache and voice limits.
func (r *registrant) schema(env *tools.Env) map[string]any {
	job := r.job(env)
	voice, ok := job.Speaker()
	limit := 0
	// Includes a character limit only when a speech voice is configured, because the limit belongs to that voice.
	if ok {
		limit = job.Limit(voice)
	}
	return schema(fsx.Tilde(job.AudioCache()), voice.Picker, limit)
}

// failure returns a JSON error payload bounded to the tool error limit.
func failure(message string) string {
	return tools.JSON(map[string]any{"error": tools.BoundError(message), "success": false})
}

func (r *registrant) speak(ctx context.Context, call *tools.Call) string {
	job := r.job(call.Env)
	args := call.Args
	if query, ok := args["find_voices"]; ok && query != nil {
		// Finding voices asks nothing and writes nothing here, so it starts at once.
		call.Starting(ctx)
		return r.find(ctx, job, query)
	}
	text, _ := args["text"].(string)
	request := speech.Call{Text: text}
	path, refusal := r.placed(call)
	if refusal != "" {
		return failure(refusal)
	}
	request.OutputPath, request.Start = path, call.Starting
	request.Instructions, _ = args["instructions"].(string)
	request.Voice, _ = args["voice_id"].(string)
	if value, ok := args["speed"]; ok && value != nil {
		speed, err := number(value)
		if err != nil {
			return tools.ErrorResult(err)
		}
		request.Speed = &speed
	}
	spoken := job.TextToSpeech(ctx, request)
	// Attaches the audio clip to the call so chat platforms can send it as a voice note or attachment when the reply does not.
	if spoken.Success {
		call.Made, call.Voice = spoken.FilePaths, spoken.VoiceCompatible
		if len(call.Made) == 0 && spoken.FilePath != "" {
			call.Made = []string{spoken.FilePath}
		}
	}
	return spoken.Result()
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

// find queries available voices when the configured provider supports voice selection.
func (r *registrant) find(ctx context.Context, job *speech.Job, query any) string {
	asked, ok := query.(map[string]any)
	if !ok {
		return failure(`find_voices must be an object, e.g. {"query": "orc"}`)
	}
	voice, ok := job.Speaker()
	if !ok {
		return failure("find_voices requires a configured text-to-speech voice for this profile. Ask the user to choose one with /voice.")
	}
	if voice.Picker == nil {
		return failure("find_voices requires a voice provider that supports per-call voice selection and voice listing. The configured voice (" +
			voice.Name + ") does not support voice search.")
	}
	page, err := voice.Picker.Find(ctx, job, asked)
	if err != nil {
		return failure(err.Error())
	}
	return tools.JSON(page)
}

// speakReturns is the shape of a text_to_speech result: the clip it made (speech.Outcome), or the voices find_voices found as the voice
// service lists them.
func speakReturns() map[string]any {
	return map[string]any{"anyOf": []any{tools.Shape(speech.Outcome{}),
		map[string]any{"type": "object", "description": "The voices find_voices found, as the voice service lists them."}}}
}

// Groups registers the Text to speech settings group.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{
		Title: "Text to speech",
		Order: 100,
		Link: &tools.GroupLink{
			ConfigSection: speechconfig.Voice,
			Label:         "Voice",
			Guidance:      "Choose the voice and text to speech service with /voice.",
			SlashCommand:  "voice",
		},
	}}
}
