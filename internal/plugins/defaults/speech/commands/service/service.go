package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Supported audio and transcript output extensions for custom command providers, built on first use.
var (
	audioFormats = sync.OnceValue(func() map[string]bool { return strs.Set("mp3", "wav", "ogg", "flac", "m4a", "aac", "amr", "opus") })
	textFormats  = sync.OnceValue(func() map[string]bool { return strs.Set("txt", "json", "srt", "vtt") })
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
	if _, setting, _ := cfg.Setting(speechconfig.OutputFormat); !audioFormats()[format] {
		format = cast.ToString(setting.DefaultValue())
	}
	every := map[string]any{"output_format": format, "voice": strings.TrimSpace(cfg.GetString(speechconfig.PluginVoice)),
		"model": strings.TrimSpace(cfg.GetString(speechconfig.PluginModel)), "speed": max(0, cast.ToFloat64(cfg.Get(speechconfig.Speed)))}
	var out []speech.Voice
	for _, p := range declared(cfg, speechconfig.TTS, speechconfig.TTSCommands, format, audioFormats(), speechconfig.SpeakWait, every,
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
	for _, p := range declared(cfg, speechconfig.STT, speechconfig.STTCommands, "txt", textFormats(), speechconfig.HearWait, every,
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
	if suffix := strings.TrimLeft(strings.ToLower(filepath.Ext(path)), "."); audioFormats()[suffix] {
		return suffix
	}
	return p.format
}

// plainValue matches shell-safe values (letters, digits, and punctuation used in model names, language tags, and versions).
// Untrusted request fields such as transcription model or language must match before being passed to a command.
// It is compiled on first use.
var plainValue = lazyRegexp(`^[A-Za-z0-9._:/@+-]*$`)

// settingValue matches profile-configured placeholder values (Unicode letters/digits, spaces, and punctuation used in voice names
// like "Eddy (English (US))"). It rejects shell metacharacters (quotes, $, backtick, ;, &, |, <, >, backslash, newlines) to guard
// against accidental injection when a command forwards arguments to another interpreter.
// It is compiled on first use.
var settingValue = lazyRegexp(`^[\p{L}\p{N} ._:/@+,=()-]*$`)

// extension matches a file extension that is safe as part of a file name icebath makes, compiled on first use.
var extension = lazyRegexp(`^\.[A-Za-z0-9]{1,10}$`)

// refused checks whether any named placeholder value violates pattern, returning a description of the first mismatch or "".
func refused(values map[string]string, pattern *regexp.Regexp, names ...string) string {
	allowed := "letters, digits and . _ : / @ + -"
	if pattern == settingValue() {
		allowed = "letters, digits, spaces and . _ : / @ + , = ( ) -"
	}
	for _, name := range names {
		if !pattern.MatchString(values[name]) {
			return fmt.Sprintf("the value for {%s} (%q) contains unsafe command-line characters. Allowed characters: %s", name,
				values[name], allowed)
		}
	}
	return ""
}

// moved moves the file from to the path to, replacing what is there, by copying when the two are on different volumes.
func moved(from, to string) error {
	if err := os.Rename(from, to); err == nil {
		return nil
	}
	if err := fsx.Copy(from, to); err != nil {
		return err
	}
	return os.Remove(from)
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
	// Write audio to a scratch file named by icebath, then move it to the requested path, since caller-supplied paths may
	// include shell metacharacters that a nested interpreter could execute.
	format := p.formatFor(output)
	written := filepath.Join(work, "output."+format)
	values := map[string]string{"input_path": text, "text_path": text, "output_path": written, "format": format,
		"voice": p.voice, "model": p.model, "speed": p.speedText(request)}
	if why := refused(values, settingValue(), "voice", "model", "format", "speed"); why != "" {
		return "", fmt.Errorf("TTS provider '%s' was not run: %s.", p.name, why)
	}
	if _, _, err := job.ShellTemplate(ctx, p.command, values, p.timeout, p.passthrough, "tts-command"); err != nil {
		if timed, ok := errors.AsType[*speech.TimeoutError](err); ok {
			secs := strconv.FormatFloat(timed.Timeout.Seconds(), 'g', 6, 64)
			if timed.Total {
				return "", fmt.Errorf("TTS provider '%s' timed out after %ss total.", p.name, secs)
			}
			return "", fmt.Errorf("TTS provider '%s' timed out after %ss without output.", p.name, secs)
		}
		if exited, ok := errors.AsType[*speech.ExitError](err); ok {
			return "", fmt.Errorf("TTS provider '%s' exited with code %d: %s", p.name, exited.Code, exited.Detail())
		}
		return "", err
	}
	if info, err := os.Stat(written); err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return "", fmt.Errorf("TTS provider '%s' did not write output at {output_path} (%s)", p.name, written)
	}
	if err := moved(written, output); err != nil {
		return "", fmt.Errorf("TTS provider '%s' wrote its audio, which could not be moved to %s: %w", p.name, output, err)
	}
	if info, err := os.Stat(output); err != nil || info.Size() <= 0 {
		return "", fmt.Errorf("TTS provider '%s' did not write output at %s", p.name, output)
	}
	return output, nil
}

// placed makes the file from readable at the path to: by a hard link, which costs nothing, then by a symbolic link, then by a copy
// when the volume or the system allows neither.
func placed(from, to string) error {
	if err := os.Link(from, to); err == nil {
		return nil
	}
	if err := os.Symlink(from, to); err == nil {
		return nil
	}
	return fsx.Copy(from, to)
}

// signal runs a lifecycle hook command asynchronously and logs any failure.
func (p program) signal(ctx context.Context, job *speech.Job, hook, template string, request speech.Request) {
	trimmed := strings.TrimSpace(template)
	values := map[string]string{"voice": p.voice, "model": p.model, "speed": p.speedText(request)}
	if why := refused(values, settingValue(), "voice", "model", "speed"); why != "" {
		log.Warn().Msgf("[TTS] %s_command for %s was not run: %s.", hook, p.name, why)
		return
	}
	bound := context.WithoutCancel(ctx)
	go func() {
		if _, _, err := job.ShellTemplate(bound, trimmed, values, p.timeout, p.passthrough, "tts-command"); err != nil {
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
	// Stages the recording in a scratch directory under a safe filename because caller-provided filenames may contain shell
	// metacharacters, preserving safe extensions so commands can infer the audio format.
	suffix := filepath.Ext(audio)
	if !extension().MatchString(suffix) {
		suffix = ""
	}
	input := filepath.Join(work, "input"+suffix)
	if err := placed(fsx.Resolved(audio), input); err != nil {
		return r.Failure(fmt.Sprintf("STT command provider '%s' failed: could not stage recording file: %v", p.name, err))
	}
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
	values := map[string]string{"input_path": input, "output_path": output, "output_dir": work, "format": format,
		"language": language, "model": hints.Model}
	// The language and the model come with the request.
	if why := refused(values, plainValue(), "language", "model"); why != "" {
		return r.Failure(fmt.Sprintf("STT command provider '%s' was not run: %s.", p.name, why))
	}
	if why := refused(values, settingValue(), "format"); why != "" {
		return r.Failure(fmt.Sprintf("STT command provider '%s' was not run: %s.", p.name, why))
	}
	log.Info().Msgf("Transcribing %s via command STT provider '%s'...", filepath.Base(audio), p.name)
	stdout, _, err := job.ShellTemplate(ctx, p.command, values, p.timeout, p.passthrough, "stt-command")
	if err != nil {
		if timed, ok := errors.AsType[*speech.TimeoutError](err); ok {
			secs := strconv.FormatFloat(timed.Timeout.Seconds(), 'g', 6, 64)
			if timed.Total {
				return r.Failure(fmt.Sprintf("STT command provider '%s' timed out after %ss total.", p.name, secs))
			}
			return r.Failure(fmt.Sprintf("STT command provider '%s' timed out after %ss without output.", p.name, secs))
		}
		if exited, ok := errors.AsType[*speech.ExitError](err); ok {
			return r.Failure(fmt.Sprintf("STT command provider '%s' exited with code %d: %s", p.name, exited.Code, exited.Detail()))
		}
		return r.Failure(fmt.Sprintf("STT command provider '%s' failed: %v", p.name, err))
	}
	text := ""
	writtenFile := ""
	if data, file, ok := findTranscriptOutput(work, output, input, audio, format); ok {
		writtenFile = file
		text = parseTranscriptOutput(speech.Decoded(data), format)
	}
	if text == "" {
		text = parseTranscriptOutput(speech.Decoded([]byte(stdout)), format)
	}
	if text == "" {
		if writtenFile != "" {
			return r.Failure(fmt.Sprintf("Command STT provider '%s' wrote %s, but no transcript text could be read from it as %s.", p.name, writtenFile, format))
		}
		if strings.TrimSpace(stdout) != "" {
			return r.Failure(fmt.Sprintf("Command STT provider '%s' wrote stdout, but no transcript text could be read from it as %s.", p.name, format))
		}
		return r.Failure(fmt.Sprintf("Command STT provider '%s' wrote neither an output file at %s nor stdout output.", p.name, output))
	}
	log.Info().Msgf("Transcribed %s via command STT provider '%s' (%d chars)", filepath.Base(audio), p.name, utf8.RuneCountInString(text))
	return r.Heard(text)
}

// readTranscriptOutput locates the transcript written to work, checking transcript.<format>, <input_stem>.<format>, and any single *.<format>.
func readTranscriptOutput(work, output, input, audio, format string) ([]byte, bool) {
	data, _, ok := findTranscriptOutput(work, output, input, audio, format)
	return data, ok
}

// findTranscriptOutput locates the transcript written to work and returns its contents and matched file path.
func findTranscriptOutput(work, output, input, audio, format string) ([]byte, string, bool) {
	ext := "." + format
	candidates := []string{
		output,
		filepath.Join(work, strings.TrimSuffix(filepath.Base(input), filepath.Ext(input))+ext),
		filepath.Join(work, strings.TrimSuffix(filepath.Base(audio), filepath.Ext(audio))+ext),
	}
	for _, candidate := range candidates {
		if data, err := os.ReadFile(candidate); err == nil {
			return data, candidate, true
		}
	}
	entries, err := os.ReadDir(work)
	if err != nil {
		return nil, "", false
	}
	var matches []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.EqualFold(filepath.Ext(entry.Name()), ext) {
			matches = append(matches, filepath.Join(work, entry.Name()))
		}
	}
	slices.Sort(matches)
	if len(matches) == 1 {
		if data, err := os.ReadFile(matches[0]); err == nil {
			return data, matches[0], true
		}
	}
	return nil, "", false
}

// parseTranscriptOutput extracts plain spoken text from txt, json, srt, or vtt output.
func parseTranscriptOutput(raw, format string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	switch format {
	case "json":
		return parseJSONTranscript(raw)
	case "srt", "vtt":
		return parseSubtitleTranscript(raw, format)
	default:
		return raw
	}
}

func parseJSONTranscript(raw string) string {
	type segment struct {
		Text string `json:"text"`
	}
	var doc struct {
		Text          string    `json:"text"`
		Transcript    string    `json:"transcript"`
		Segments      []segment `json:"segments"`
		Transcription []segment `json:"transcription"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err == nil {
		if t := strings.TrimSpace(doc.Text); t != "" {
			return t
		}
		if t := strings.TrimSpace(doc.Transcript); t != "" {
			return t
		}
		var parts []string
		for _, seg := range append(doc.Segments, doc.Transcription...) {
			if t := strings.TrimSpace(seg.Text); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, " ")
	}
	var arr []segment
	if err := json.Unmarshal([]byte(raw), &arr); err == nil {
		var parts []string
		for _, seg := range arr {
			if t := strings.TrimSpace(seg.Text); t != "" {
				parts = append(parts, t)
			}
		}
		return strings.Join(parts, " ")
	}
	return raw
}

func parseSubtitleTranscript(raw, format string) string {
	norm := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	if !strings.Contains(norm, "-->") && !strings.HasPrefix(norm, "WEBVTT") {
		return raw
	}
	var cues []string
	var block []string
	flush := func() {
		if len(block) == 0 {
			return
		}
		defer func() { block = block[:0] }()
		first := strings.TrimSpace(block[0])
		if format == "vtt" {
			for _, prefix := range []string{"WEBVTT", "NOTE", "STYLE", "REGION"} {
				if first == prefix || strings.HasPrefix(first, prefix+" ") || strings.HasPrefix(first, prefix+"\t") {
					return
				}
			}
		}
		arrow := slices.IndexFunc(block, func(line string) bool { return strings.Contains(line, "-->") })
		if arrow < 0 {
			return
		}
		for _, line := range block[arrow+1:] {
			cleaned := strings.TrimSpace(html.UnescapeString(stripSubtitleTags(line)))
			if cleaned != "" {
				cues = append(cues, cleaned)
			}
		}
	}
	for line := range strings.SplitSeq(norm, "\n") {
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		block = append(block, line)
	}
	flush()
	return strings.Join(cues, " ")
}

func stripSubtitleTags(line string) string {
	var b strings.Builder
	inTag := false
	for i := 0; i < len(line); i++ {
		switch {
		case !inTag && line[i] == '<':
			if end := strings.IndexByte(line[i:], '>'); end > 1 {
				inTag = true
				continue
			}
			b.WriteByte(line[i])
		case inTag && line[i] == '>':
			inTag = false
		case !inTag:
			b.WriteByte(line[i])
		}
	}
	return b.String()
}
