// Package service implements user-configured local CLI commands for TTS and STT.
package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Supported audio and transcript output extensions for custom command providers.
var (
	audioFormats = strs.Set("mp3", "wav", "ogg", "flac", "m4a", "aac", "amr", "opus")
	textFormats  = strs.Set("txt", "json", "srt", "vtt")
)

// Reserved built-in provider names that custom commands cannot shadow.
var (
	builtinVoices      = []string{"edge", "elevenlabs", "openai", "minimax", "xai", "mistral", "gemini", "neutts", "kittentts", "piper", "deepinfra"}
	builtinRecognizers = []string{"local", "local_command", "groq", "openai", "mistral", "xai", "elevenlabs", "deepinfra", speech.None}
)

func Register(registry *speech.Registry) {
	registry.Register(programs{})
}

// programs reads custom TTS and STT command definitions dynamically from config.
type programs struct{}

// program holds the parsed command configuration for a single custom provider.
type program struct {
	name, command, format, voice, model, language string
	speed                                         float64
	timeout                                       time.Duration
	compatible, normalize                         bool
	limit                                         int
	passthrough                                   []string
	warm, release                                 string
}

// parse extracts a command provider from raw config using the given defaults,
// returning false when command is empty or type is not a command. Unrecognized formats keep the default,
// and timeouts shorter than 1s are ignored.
func parse(name string, raw any, format string, formats map[string]bool, timeout time.Duration) (program, bool) {
	entry := cast.ToStringMap(raw)
	command := strings.TrimSpace(cast.ToString(entry["command"]))
	kind := strings.ToLower(strings.TrimSpace(cast.ToString(entry["type"])))
	if command == "" || kind != "" && kind != "command" {
		return program{}, false
	}
	p := program{name: name, command: command, format: format, timeout: timeout, limit: speechconfig.SpeakLimit}
	for _, key := range []string{"output_format", "format"} {
		if v := strings.ToLower(strings.TrimSpace(cast.ToString(entry[key]))); formats[v] {
			p.format = v
		}
	}
	p.voice, p.model, p.language = strings.TrimSpace(cast.ToString(entry["voice"])), strings.TrimSpace(cast.ToString(entry["model"])),
		strings.TrimSpace(cast.ToString(entry["language"]))
	if speed, err := cast.ToFloat64E(entry["speed"]); err == nil {
		p.speed = max(0, speed)
	}
	for _, key := range []string{"timeout_seconds", "timeout"} {
		if value, ok := entry[key]; ok && value != nil {
			if s := speech.Seconds(value, time.Second); s >= 1 {
				p.timeout = time.Duration(s * float64(time.Second))
			}
		}
	}
	p.compatible, p.normalize = cast.ToBool(entry["voice_compatible"]), cast.ToBool(entry["normalize"])
	if n := cast.ToInt(entry["max_text_length"]); n > 0 {
		p.limit = n
	}
	for _, name := range cast.ToStringSlice(entry["env_passthrough"]) {
		if name = strings.TrimSpace(name); name != "" {
			p.passthrough = append(p.passthrough, name)
		}
	}
	p.warm, p.release = cast.ToString(entry["warm_command"]), cast.ToString(entry["release_command"])
	return p, true
}

// declared collects custom command providers under providers and section, skipping reserved names.
func declared(cfg *config.Config, section, providers, format string, formats map[string]bool, timeout time.Duration, every map[string]any,
	reserved ...string) []program {
	found := map[string]program{}
	add := func(entries map[string]any, direct bool) {
		for _, name := range slices.Sorted(maps.Keys(entries)) {
			key := speech.Normal(name)
			if _, taken := found[key]; key == "" || taken || key == "providers" || slices.Contains(reserved, key) {
				continue
			}
			raw := entries[name]
			if direct {
				raw = filled(raw, every)
			}
			if p, ok := parse(key, raw, format, formats, timeout); ok {
				found[key] = p
			}
		}
	}
	// Direct section entries inherit global defaults before parsing.
	add(cast.ToStringMap(cfg.Get(providers)), false)
	add(cast.ToStringMap(cfg.Get(section)), true)
	out := make([]program, 0, len(found))
	for _, key := range slices.Sorted(maps.Keys(found)) {
		out = append(out, found[key])
	}
	return out
}

// filled merges missing or blank entry fields from shared defaults.
func filled(raw any, every map[string]any) map[string]any {
	entry := maps.Clone(cast.ToStringMap(raw))
	if entry == nil {
		entry = map[string]any{}
	}
	for field, value := range every {
		switch own := entry[field].(type) {
		case nil:
			entry[field] = value
		case string:
			if strings.TrimSpace(own) == "" {
				entry[field] = value
			}
		default:
			if cast.ToFloat64(own) == 0 {
				entry[field] = value
			}
		}
	}
	return entry
}

// Voices returns configured local TTS command providers.
func (programs) Voices(cfg *config.Config) []speech.Voice {
	format := strings.ToLower(strings.TrimSpace(cfg.GetString(speechconfig.OutputFormat)))
	// Fall back to the default setting if the configured format is unsupported by command providers.
	if _, setting, _ := cfg.Setting(speechconfig.OutputFormat); !audioFormats[format] {
		format = cast.ToString(setting.DefaultValue())
	}
	every := map[string]any{"output_format": format, "voice": strings.TrimSpace(cfg.GetString(speechconfig.PluginVoice)),
		"model": strings.TrimSpace(cfg.GetString(speechconfig.PluginModel)), "speed": max(0, cast.ToFloat64(cfg.Get(speechconfig.Speed)))}
	var out []speech.Voice
	for _, p := range declared(cfg, speechconfig.TTS, speechconfig.TTSCommands, format, audioFormats, speechconfig.SpeakWait, every,
		builtinVoices...) {
		v := speech.Voice{Name: p.name, Title: p.name, About: "Custom local TTS command", Label: "command TTS provider '" + p.name + "'",
			Local: true, Program: true, Limit: func(*speech.Job) int { return p.limit }, Format: p.format,
			Synthesize: func(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
				return p.synthesize(ctx, job, request)
			},
		}
		if p.compatible {
			v.Opus = speech.OptedOpus
		}
		if strings.TrimSpace(p.warm) != "" {
			v.Warm = func(ctx context.Context, job *speech.Job) (speech.Warmth, error) {
				p.signal(ctx, job, "warm", p.warm, speech.Request{})
				return speech.WarmSignalled, nil
			}
		}
		if strings.TrimSpace(p.release) != "" {
			v.Release = func(ctx context.Context, job *speech.Job) error {
				p.signal(ctx, job, "release", p.release, speech.Request{})
				return nil
			}
		}
		out = append(out, v)
	}
	return out
}

func (programs) Recognizers(cfg *config.Config) []speech.Recognizer {
	var out []speech.Recognizer
	every := map[string]any{"language": strings.TrimSpace(cfg.GetString(speechconfig.Language))}
	for _, p := range declared(cfg, speechconfig.STT, speechconfig.STTCommands, "txt", textFormats, speechconfig.HearWait, every,
		builtinRecognizers...) {
		out = append(out, speech.Recognizer{Name: p.name, Title: p.name, About: "Custom local STT command", Label: "command: " + p.name,
			Program:  true,
			Model:    func(job *speech.Job, model string) string { return strs.Filled(model, p.model) },
			Language: func(*speech.Job) string { return p.language },
			Transcribe: func(ctx context.Context, job *speech.Job, path string, hints speech.Hints) speech.Transcript {
				return p.transcribe(ctx, job, path, hints)
			},
		})
	}
	return out
}

func (programs) Engines(*config.Config) []speech.Engine { return nil }

// pythonFloat formats v matching Python str(float), keeping ".0" for whole numbers.
func pythonFloat(v float64) string {
	text := strconv.FormatFloat(v, 'g', -1, 64)
	if !strings.ContainsAny(text, ".eE") && !strings.Contains(text, "Inf") && !strings.Contains(text, "NaN") {
		text += ".0"
	}
	return text
}

// speedText returns the request speed if positive, otherwise the configured provider speed.
func (p program) speedText(request speech.Request) string {
	if request.Speed > 0 {
		return pythonFloat(request.Speed)
	}
	if p.speed > 0 {
		return pythonFloat(p.speed)
	}
	return ""
}

// formatFor returns the audio format matching path's extension if supported, otherwise the provider default.
func (p program) formatFor(path string) string {
	if suffix := strings.TrimLeft(strings.ToLower(filepath.Ext(path)), "."); audioFormats[suffix] {
		return suffix
	}
	return p.format
}

func (p program) synthesize(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
	output := fsx.ExpandHome(request.Path)
	if err := os.MkdirAll(filepath.Dir(output), 0o777); err != nil {
		return "", err
	}
	if fsx.Exists(output) {
		if err := os.Remove(output); err != nil {
			return "", err
		}
	}
	work, err := os.MkdirTemp(job.Scratch(), "icebath-cmd-tts-"+p.name+"-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	text := filepath.Join(work, "input.txt")
	if err := os.WriteFile(text, []byte(request.Text), 0o666); err != nil {
		return "", err
	}
	command := speech.Render(p.command, map[string]string{"input_path": text, "text_path": text, "output_path": output, "format": p.formatFor(output),
		"voice": p.voice, "model": p.model, "speed": p.speedText(request)})
	if _, _, err := job.Shell(ctx, command, p.timeout, p.passthrough, "tts-command"); err != nil {
		if _, ok := errors.AsType[*speech.TimeoutError](err); ok {
			return "", fmt.Errorf("TTS provider '%s' timed out after %ss", p.name, strconv.FormatFloat(p.timeout.Seconds(), 'g', 6, 64))
		}
		if exited, ok := errors.AsType[*speech.ExitError](err); ok {
			return "", fmt.Errorf("TTS provider '%s' exited with code %d: %s", p.name, exited.Code, exited.Detail())
		}
		return "", err
	}
	if info, err := os.Stat(output); err != nil || info.Size() <= 0 {
		return "", fmt.Errorf("TTS provider '%s' did not write output at %s", p.name, output)
	}
	return output, nil
}

// signal runs a lifecycle hook command asynchronously and logs any failure.
func (p program) signal(ctx context.Context, job *speech.Job, hook, template string, request speech.Request) {
	command := speech.Render(strings.TrimSpace(template), map[string]string{"voice": p.voice, "model": p.model, "speed": p.speedText(request)})
	bound := context.WithoutCancel(ctx)
	go func() {
		if _, _, err := job.Shell(bound, command, p.timeout, p.passthrough, "tts-command"); err != nil {
			log.Debug().Msgf("[TTS] %s_command for %s failed: %s", hook, p.name, err)
		}
	}()
}

func (p program) transcribe(ctx context.Context, job *speech.Job, path string, hints speech.Hints) speech.Transcript {
	r := speech.Recognizer{Name: p.name}
	if hints.Prompt != "" {
		speech.PromptIgnored(fmt.Sprintf("Command STT provider '%s'", p.name))
	}
	audio := fsx.ExpandHome(path)
	if !fsx.Exists(audio) {
		return r.Failure("Audio file not found: " + path)
	}
	format := p.format
	language := strs.Filled(hints.Language, "en")
	work, err := os.MkdirTemp(job.Scratch(), "icebath-cmd-stt-"+p.name+"-")
	if err != nil {
		return r.Failure(fmt.Sprintf("STT command provider '%s' failed: %v", p.name, err))
	}
	defer os.RemoveAll(work)
	input := fsx.Resolved(audio)
	if p.normalize {
		converted, why := job.Compact(ctx, input, work)
		if converted == "" {
			return r.Failure(fmt.Sprintf("stt.providers.%s.normalize: true but the audio could not be normalized for the command provider: %s", p.name,
				strs.Filled(why, "unknown ffmpeg failure")))
		}
		log.Info().Msgf("Normalized %s to 16 kHz mono for command STT provider '%s'", filepath.Base(audio), p.name)
		input = converted
	}
	output := filepath.Join(work, "transcript."+format)
	command := speech.Render(p.command, map[string]string{"input_path": input, "output_path": output, "output_dir": work, "format": format,
		"language": language, "model": hints.Model})
	log.Info().Msgf("Transcribing %s via command STT provider '%s'...", filepath.Base(audio), p.name)
	stdout, _, err := job.Shell(ctx, command, p.timeout, p.passthrough, "stt-command")
	if err != nil {
		if _, ok := errors.AsType[*speech.TimeoutError](err); ok {
			return r.Failure(fmt.Sprintf("STT command provider '%s' timed out after %ss", p.name, strconv.FormatFloat(p.timeout.Seconds(), 'g', 6, 64)))
		}
		if exited, ok := errors.AsType[*speech.ExitError](err); ok {
			return r.Failure(fmt.Sprintf("STT command provider '%s' exited with code %d: %s", p.name, exited.Code, exited.Detail()))
		}
		return r.Failure(fmt.Sprintf("STT command provider '%s' failed: %v", p.name, err))
	}
	text := ""
	if data, err := os.ReadFile(output); err == nil {
		text = speech.Decoded(data)
	}
	if text == "" {
		text = strings.TrimSpace(stdout)
	}
	if text == "" {
		return r.Failure(fmt.Sprintf("Command STT provider wrote neither an output file at %s nor stdout output", output))
	}
	log.Info().Msgf("Transcribed %s via command STT provider '%s' (%d chars)", filepath.Base(audio), p.name, utf8.RuneCountInString(text))
	return r.Heard(text)
}
