package speech

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const speedKey = speechconfig.Speed

// Default maximum character count per TTS request when neither the voice nor config specifies one.
const fallbackLimit = 4000

// Chat platforms that display Ogg Opus audio as voice bubbles.
var bubblePlatforms = setOf("telegram", "matrix", "feishu", "whatsapp", "signal")

// Built-in upload limits per chat platform, with "default" as fallback.
var platformLimits = sync.OnceValue(func() map[string]Delivery {
	return map[string]Delivery{
		"discord":  {Platform: "discord", MaxFileBytes: 10 << 20, SafetyRatio: speechconfig.DefaultFill},
		"telegram": {Platform: "telegram", MaxFileBytes: 50 << 20, SafetyRatio: speechconfig.DefaultFill},
		"default":  {Platform: "default", MaxFileBytes: 10 << 20, SafetyRatio: speechconfig.DefaultFill},
	}
})

// Display titles for built-in chat platforms.
var appTitles = sync.OnceValue(func() map[string]string {
	return map[string]string{"telegram": "Telegram", "discord": "Discord", "matrix": "Matrix", "feishu": "Feishu", "whatsapp": "WhatsApp",
		"signal": "Signal"}
})

// mediaDirective matches a MEDIA: directive followed by a quoted, drive-letter, or home-relative or absolute path.
var mediaDirective = compiled("(?i)media:\\s*[`'\"*_]*(?:[`'\"]|[a-z]:[/\\\\]|~?/)")

// Delivery stores resolved upload limits for the target chat platform.
type Delivery struct {
	Platform     string  `json:"platform"`
	MaxFileBytes int     `json:"max_file_bytes"`
	SafetyRatio  float64 `json:"-"`
	TargetBytes  int     `json:"target_file_bytes"`
}

// Call configures a single text_to_speech synthesis request.
type Call struct {
	Text string
	// Absolute or home-relative path to save audio, or empty to use the audio cache.
	OutputPath string
	// Optional speech rate multiplier, or nil for default.
	Speed        *float64
	Instructions string
	// Per-call voice override when the provider supports Picker.
	Voice string
	// Speech indicates Text is already cleaned for TTS and skips Spoken().
	Speech bool
	// Optional callback invoked after validation and right before creating directories and writing audio (such as a tool call's Starting hook).
	Start func(ctx context.Context)
}

// Outcome stores the result payload returned to the model after synthesis.
type Outcome struct {
	Success         bool      `json:"success"`
	Error           string    `json:"error,omitempty"`
	FilePath        string    `json:"file_path" tools:"saved"`
	FilePaths       []string  `json:"file_paths" tools:"saved"`
	MediaTag        string    `json:"media_tag"`
	Provider        string    `json:"provider"`
	VoiceCompatible bool      `json:"voice_compatible"`
	ChunkCount      int       `json:"chunk_count"`
	DeliveryFiles   int       `json:"delivery_file_count"`
	CombinedChunks  bool      `json:"combined_chunks"`
	DeliveryProfile *Delivery `json:"delivery_profile"`
	// Indicates an output_path rejection that should be returned untruncated.
	refusal bool
}

func failed(message string) Outcome { return Outcome{Error: message} }

func refused(message string) Outcome { return Outcome{Error: message, refusal: true} }

// Result formats the outcome as JSON, preserving full text for path refusals and bounding other errors.
func (o Outcome) Result() string {
	switch {
	case o.Success:
		return tools.JSON(o)
	case o.refusal:
		return tools.JSON(struct {
			Success bool   `json:"success"`
			Error   string `json:"error"`
		}{Error: o.Error})
	}
	return tools.JSON(map[string]any{"error": tools.BoundError(o.Error), "success": false})
}

// ttsPlace is the slash command that shows the text-to-speech settings, named in TTS configuration error messages.
const ttsPlace = "/settings " + speechconfig.TTS

// chosenVoice returns the normalized voice name configured in tts.provider, or empty for Automatic.
func (j *Job) chosenVoice() string {
	if chosen := Chosen(j.Config, speechconfig.TTSProvider); chosen != speechconfig.AutoVoice {
		return chosen
	}
	return ""
}

// AutomaticVoice selects the first ready voice: the ones that run on this computer and the user's own commands before the online
// services, each group in registration order.
func (j *Job) AutomaticVoice() (Voice, Standing, bool) {
	var online []Voice
	seen := map[string]bool{}
	for _, voice := range j.Speech.Voices(j.Config) {
		if seen[voice.Name] {
			continue
		}
		seen[voice.Name] = true
		if !voice.Local && !voice.Program {
			online = append(online, voice)
			continue
		}
		if standing := j.VoiceStanding(voice); standing.Hindrance == nil {
			return voice, standing, true
		}
	}
	for _, voice := range online {
		if standing := j.VoiceStanding(voice); standing.Hindrance == nil {
			return voice, standing, true
		}
	}
	return Voice{}, Standing{}, false
}

// speaker returns the configured tts.provider voice or the Automatic selection along with its name. It returns false when
// the configured name is unknown (returning that name) or when Automatic cannot find a ready voice (returning ""). No fallback
// substitutes for an explicitly chosen voice.
func (j *Job) speaker() (Voice, string, bool) {
	chosen := j.chosenVoice()
	if chosen == "" {
		voice, _, ok := j.AutomaticVoice()
		return voice, voice.Name, ok
	}
	voice, ok := j.Speech.Voice(j.Config, chosen)
	return voice, chosen, ok
}

// unspoken says why no voice reads text aloud: none has the configured name, or Automatic found none ready when name is empty.
func unspoken(name string) string {
	if name == "" {
		return "No text-to-speech service is ready. Configure a service in " + ttsPlace + "."
	}
	return "Unknown text-to-speech service " + name + ". Choose a service with /speech <service>."
}

// Speaking describes the voice that reads replies aloud and its readiness state.
type Speaking struct {
	// Effective voice name (configured, selected by Automatic, or None).
	Name string
	// Configured tts.provider value, or empty for Automatic.
	Chosen string
	// Resolved Voice metadata (zero value if unregistered).
	Voice    Voice
	Standing Standing
	// Blocking prerequisite preventing speech, or nil if ready.
	Hindrance *Hindrance
}

// Speaking resolves the voice that reads replies aloud and any blocking prerequisite for the profile.
func (j *Job) Speaking() Speaking {
	chosen := j.chosenVoice()
	if chosen == "" {
		if voice, standing, ok := j.AutomaticVoice(); ok {
			return Speaking{Name: voice.Name, Voice: voice, Standing: standing}
		}
		return Speaking{Name: None, Standing: Standing{State: CantRun}, Hindrance: &Hindrance{Cause: "no text-to-speech service is ready",
			Lack: LacksService}}
	}
	voice, ok := j.Speech.Voice(j.Config, chosen)
	if !ok {
		return Speaking{Name: chosen, Chosen: chosen, Standing: Standing{State: CantRun}, Hindrance: &Hindrance{
			Cause: "unknown text-to-speech service " + chosen, Lack: LacksService, Service: chosen}}
	}
	standing := j.VoiceStanding(voice)
	return Speaking{Name: chosen, Chosen: chosen, Voice: voice, Standing: standing, Hindrance: standing.Hindrance}
}

// CanSpeak reports whether the voice that reads replies aloud is ready to run without installing anything.
func (j *Job) CanSpeak() bool {
	return j.Speaking().Hindrance == nil
}

// Speaker returns the voice that reads replies aloud for building tool schemas, or false when none does.
func (j *Job) Speaker() (Voice, bool) {
	voice, _, ok := j.speaker()
	return voice, ok
}

// Limit returns the per-request character cap for voice (tts.<name>.max_text_length, voice.Limit, or 4000).
func (j *Job) Limit(voice Voice) int {
	if n := j.Config.GetInt(Key(speechconfig.TTS+"."+voice.Name, speechconfig.MaxTextLength)); n > 0 {
		return n
	}
	if voice.Limit != nil {
		if n := voice.Limit(j); n > 0 {
			return n
		}
	}
	return fallbackLimit
}

// delivery resolves upload limits for j.Platform, merging tts.delivery_profiles overrides over built-in defaults.
func (j *Job) delivery() Delivery {
	key := cmp.Or(Normal(j.Platform), "default")
	limits := platformLimits()
	base, ok := limits[key]
	if !ok {
		base = limits["default"]
	}
	base.Platform = key
	// Match platform names case-insensitively with surrounding whitespace trimmed.
	for name, entry := range cast.ToStringMap(j.Config.Get(speechconfig.Delivery)) {
		own, ok := entry.(map[string]any)
		if !ok || Normal(name) != key {
			continue
		}
		if n := cast.ToInt(own["max_file_bytes"]); n > 0 {
			base.MaxFileBytes = n
		}
		if ratio := cast.ToFloat64(own["safety_ratio"]); ratio > 0 && ratio <= 1 {
			base.SafetyRatio = ratio
		}
	}
	base.TargetBytes = max(1, int(float64(base.MaxFileBytes)*base.SafetyRatio))
	return base
}

// AudioCache returns the profile's audio cache directory for generated speech files.
func (j *Job) AudioCache() string {
	return filepath.Join(j.Config.ProfileDir(j.Config.Profile()), "cache", "audio")
}

// TextToSpeech synthesizes call.Text into audio files packed within the target platform's upload limits.
func (j *Job) TextToSpeech(ctx context.Context, call Call) Outcome {
	if strings.TrimSpace(call.Text) == "" {
		return failed("Text is required")
	}
	text := call.Text
	if !call.Speech {
		text = Spoken(text)
	}
	if strings.TrimSpace(text) == "" {
		return failed("Text is empty after TTS cleanup")
	}
	voice, name, ok := j.speaker()
	if !ok {
		return failed(unspoken(name))
	}
	if voice.Resident || voice.Release != nil {
		j.Speech.beginDirect(voice.Name)
		defer j.Speech.endDirect(ctx, j)
	}
	limit := j.Limit(voice)
	request := Request{Instructions: call.Instructions}
	if call.Speed != nil {
		request.Speed = math.Max(0.25, math.Min(4, *call.Speed))
	}
	if picked := strings.TrimSpace(call.Voice); picked != "" {
		if voice.Picker == nil {
			log.Warn().Msgf("Ignoring per-call TTS voice_id; tts.provider is %q", name)
		} else if err := voice.Picker.Valid(picked); err != nil {
			return failed(err.Error())
		} else {
			request.Voice = picked
		}
	}
	chunks := Split(text, limit)
	if len(chunks) == 0 {
		return failed("Text is required")
	}
	if len(chunks) > 1 {
		log.Info().Msgf("TTS text for provider %s split into %d chunks (input=%d chars, cap=%d)", name, len(chunks),
			utf8.RuneCountInString(text), limit)
	}
	// Mark voice-message outputs as Ogg bubbles or platform-convertible voice notes.
	note := j.noteFormat()
	bubbles := note == "ogg"
	profile := j.delivery()
	base, refusal := j.outputPath(call.OutputPath, voice, bubbles)
	if refusal != "" {
		return refused(refusal)
	}
	if call.Start != nil {
		call.Start(ctx)
	}
	if err := os.MkdirAll(filepath.Dir(base), 0o777); err != nil {
		return failed(fmt.Sprintf("TTS generation failed (%s): %s", voice.Name, plain(err)))
	}
	made := map[string]bool{}
	var kept []string
	defer func() {
		final := map[string]bool{}
		for _, p := range kept {
			final[absolute(p)] = true
		}
		for p := range made {
			if !final[absolute(p)] {
				os.Remove(p)
			}
		}
	}()
	encoded, results, failure := j.synthesizeAll(ctx, voice, chunks, base, request, bubbles, made)
	if failure != nil {
		return *failure
	}
	compatible := true
	for _, r := range results {
		compatible = compatible && r.VoiceCompatible
	}
	deliveryBase := strings.TrimSuffix(base, filepath.Ext(base)) + filepath.Ext(encoded[0])
	paths, combined, err := j.pack(ctx, encoded, deliveryBase, profile, compatible)
	if err != nil {
		family := "TTS long-form generation failed"
		if IsConfig(err) {
			family = "TTS delivery error"
		}
		message := fmt.Sprintf("%s (%s): %s", family, voice.Name, plain(err))
		log.Error().Msg(message)
		return failed(message)
	}
	kept = paths
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			message := fmt.Sprintf("TTS long-form generation failed (%s): %s", voice.Name, plain(err))
			log.Error().Msg(message)
			return failed(message)
		}
		log.Info().Msgf("TTS audio saved: %s (%s bytes, provider: %s)", p, strs.Thousands(info.Size()), voice.Name)
	}
	// Tag convertible formats as voice notes so the platform adapter converts them on send.
	_, converts := voiceNotes()[note]
	return Outcome{Success: true, FilePath: paths[0], FilePaths: paths, MediaTag: mediaTag(paths, compatible || converts && !bubbles),
		Provider:        cmp.Or(results[0].Provider, name),
		VoiceCompatible: compatible, ChunkCount: len(chunks), DeliveryFiles: len(paths), CombinedChunks: combined, DeliveryProfile: &profile}
}

// mediaTag formats MEDIA lines, prepending [[audio_as_voice]] when bubble is true.
func mediaTag(paths []string, bubble bool) string {
	lines := make([]string, len(paths))
	for i, p := range paths {
		lines[i] = "MEDIA:" + p
	}
	tag := strings.Join(lines, "\n")
	if bubble {
		return "[[audio_as_voice]]\n" + tag
	}
	return tag
}

// plain formats an error for display, normalizing missing-binary and filesystem path errors.
func plain(err error) string {
	if missing, ok := errors.AsType[*exec.Error](err); ok {
		return missing.Name + " is not installed or not on PATH"
	}
	if path, ok := errors.AsType[*fs.PathError](err); ok {
		return path.Err.Error() + ": " + path.Path
	}
	return err.Error()
}

// family classifies a synthesis error into a concise category for model feedback.
func family(err error) string {
	switch {
	case IsConfig(err):
		return "TTS configuration error"
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return "TTS dependency missing"
	}
	if _, ok := errors.AsType[*DependencyError](err); ok {
		return "TTS dependency missing"
	}
	if _, ok := errors.AsType[*exec.Error](err); ok {
		return "TTS dependency missing"
	}
	return "TTS generation failed"
}

// unsafePath reports whether p contains control characters or Unicode line separators.
func unsafePath(p string) bool {
	return strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == 0x7f || r == ' ' || r == ' ' || r == '\u0085' })
}

func traversal(p string) bool {
	for _, part := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return true
		}
	}
	return false
}

// outputPath validates given or generates a timestamped path in AudioCache, returning a non-empty refusal message for unsafe paths and
// for a path that is neither absolute nor under the home folder. It creates nothing.
func (j *Job) outputPath(given string, voice Voice, bubbles bool) (string, string) {
	var path string
	if given != "" {
		switch {
		case unsafePath(given):
			return "", "output_path contains control characters or line separators. Use a plain filesystem path."
		case mediaDirective().MatchString(given):
			return "", "output_path must not contain a media directive (MEDIA:<path>). Use a plain filesystem path."
		case traversal(given):
			return "", fmt.Sprintf("output_path contains a '..' traversal component: %s. Use an absolute path, or one relative to the session's "+
				"folder, without '..'.", given)
		}
		path = fsx.ExpandHome(given)
		// Reject relative paths because resolving against the process working directory would write outside the session folder.
		// Callers resolve relative paths against the session directory first.
		if !filepath.IsAbs(path) {
			return "", fmt.Sprintf("output_path %s is relative, and no folder was given to save it in. Use an absolute path.", given)
		}
		if voice.Format != "" {
			path = strings.TrimSuffix(path, filepath.Ext(path)) + "." + voice.Format
		}
		if j.Unwritable != nil {
			if reason := j.Unwritable(path); reason != "" {
				return "", fmt.Sprintf("output_path %s cannot be written. %s Choose a normal audio output location.", path, strs.Full(reason))
			}
		}
	} else {
		ext := "mp3"
		switch {
		case voice.Format != "":
			ext = voice.Format
		case bubbles && voice.Opus == NativeOpus:
			ext = "ogg"
		}
		now := time.Now()
		path = filepath.Join(j.AudioCache(), fmt.Sprintf("tts_%s_%06d.%s", now.Format("20060102_150405"), now.Nanosecond()/1000, ext))
	}
	return path, ""
}

// synthesizeAll synthesizes all chunks sequentially into files based on base, recording all created paths in made.
func (j *Job) synthesizeAll(ctx context.Context, voice Voice, chunks []string, base string, request Request, bubbles bool,
	made map[string]bool) ([]string, []Outcome, *Outcome) {
	var encoded []string
	var results []Outcome
	stem, ext := strings.TrimSuffix(filepath.Base(base), filepath.Ext(base)), filepath.Ext(base)
	for i, chunk := range chunks {
		path := base
		if len(chunks) > 1 {
			path = filepath.Join(filepath.Dir(base), fmt.Sprintf("%s.chunk%03d%s", stem, i+1, ext))
		}
		if fsx.Lexists(path) {
			name := filepath.Base(path)
			path = filepath.Join(filepath.Dir(path), "."+strings.TrimSuffix(name, filepath.Ext(name))+"."+strs.Random(16)+filepath.Ext(name))
		}
		made[path] = true
		piece := request
		piece.Text, piece.Path = chunk, path
		result := j.single(ctx, voice, piece, bubbles)
		if !result.Success {
			failure := failed(fmt.Sprintf("TTS chunk %d failed (%s): %s", i+1, voice.Name, cmp.Or(result.Error, "unknown error")))
			return nil, nil, &failure
		}
		if info, err := os.Stat(result.FilePath); err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			failure := failed(fmt.Sprintf("TTS long-form generation failed (%s): TTS chunk %d did not produce final audio: %s", voice.Name, i+1, result.FilePath))
			return nil, nil, &failure
		}
		made[result.FilePath] = true
		encoded = append(encoded, result.FilePath)
		results = append(results, result)
	}
	return encoded, results, nil
}

// single synthesizes one chunk, repairs mislabelled .ogg containers, and converts to a voice bubble when appropriate.
func (j *Job) single(ctx context.Context, voice Voice, request Request, bubbles bool) Outcome {
	log.Info().Msgf("Generating speech with %s...", cmp.Or(voice.Label, voice.Title))
	path, err := voice.Synthesize(ctx, j, request)
	if err != nil {
		if absent, ok := errors.AsType[*AbsentError](err); ok {
			return failed(absent.Message)
		}
		message := fmt.Sprintf("%s (%s): %s", family(err), voice.Name, plain(err))
		log.Error().Msg(message)
		return failed(message)
	}
	path = cmp.Or(path, request.Path)
	if info, err := os.Stat(path); err != nil || info.Size() == 0 {
		return failed(fmt.Sprintf("TTS generation produced no output (provider: %s)", voice.Name))
	}
	path = j.repairOgg(ctx, path)
	final, compatible := j.bubble(ctx, voice, path, bubbles)
	info, err := os.Stat(final)
	if err != nil {
		message := fmt.Sprintf("TTS generation failed (%s): %s", voice.Name, plain(err))
		log.Error().Msg(message)
		return failed(message)
	}
	log.Info().Msgf("TTS audio saved: %s (%s bytes, provider: %s)", final, strs.Thousands(info.Size()), voice.Name)
	return Outcome{Success: true, FilePath: final, Provider: voice.Name, VoiceCompatible: compatible}
}

// repairOgg transcodes non-Ogg audio written to a .ogg path into Ogg/Opus, or renames it to its true extension.
func (j *Job) repairOgg(ctx context.Context, path string) string {
	if !strings.HasSuffix(path, ".ogg") {
		return path
	}
	container := sniff(path)
	if container == "" || container == "ogg" {
		return path
	}
	log.Info().Msgf("TTS wrote %s audio into a .ogg path (%s); transcoding to Ogg/Opus", container, path)
	if repaired := j.Opus(ctx, path, path); repaired != "" {
		return repaired
	}
	honest := strings.TrimSuffix(path, ".ogg") + "." + container
	if os.Rename(path, honest) != nil {
		return path
	}
	log.Warn().Msgf("Could not transcode %s to Ogg/Opus; renamed to %s", path, honest)
	return honest
}

// bubble returns the final audio path and whether it is compatible with platform voice bubbles.
func (j *Job) bubble(ctx context.Context, voice Voice, path string, bubbles bool) (string, bool) {
	ogg := strings.HasSuffix(path, ".ogg")
	switch {
	case voice.Opus == OptedOpus:
		if !ogg {
			if converted := j.Opus(ctx, path, strings.TrimSuffix(path, filepath.Ext(path))+".ogg"); converted != "" {
				path = converted
			}
		}
		return path, strings.HasSuffix(path, ".ogg")
	case voice.Opus == TranscodedOpus && bubbles && !ogg:
		if converted := j.Opus(ctx, path, strings.TrimSuffix(path, filepath.Ext(path))+".ogg"); converted != "" {
			return converted, true
		}
		return path, false
	}
	return path, voice.Opus == NativeOpus && bubbles && ogg
}

// Split breaks text into chunks under limit characters at sentence, word, or hard rune boundaries.
func Split(text string, limit int) []string {
	if limit <= 0 {
		limit = fallbackLimit
	}
	normalized := strs.Line(text)
	if normalized == "" {
		return nil
	}
	if utf8.RuneCountInString(normalized) <= limit {
		return []string{normalized}
	}
	var sentences []string
	start, previous := 0, rune(0)
	for i, r := range normalized {
		if r == ' ' && strings.ContainsRune(".!?;:,", previous) {
			sentences = append(sentences, normalized[start:i])
			start = i + 1
		}
		previous = r
	}
	sentences = append(sentences, normalized[start:])
	var expanded []string
	for _, sentence := range sentences {
		if sentence = strings.TrimSpace(sentence); sentence == "" {
			continue
		}
		if utf8.RuneCountInString(sentence) <= limit {
			expanded = append(expanded, sentence)
		} else {
			expanded = append(expanded, packUnder(strings.Fields(sentence), limit, true)...)
		}
	}
	return packUnder(expanded, limit, false)
}

// packUnder greedily joins pieces with spaces under limit, optionally hard-splitting oversized single pieces when cut is true.
func packUnder(pieces []string, limit int, cut bool) []string {
	var chunks []string
	current := ""
	for _, piece := range pieces {
		if cut && utf8.RuneCountInString(piece) > limit {
			if current != "" {
				chunks = append(chunks, current)
				current = ""
			}
			runes := []rune(piece)
			for i := 0; i < len(runes); i += limit {
				chunks = append(chunks, string(runes[i:min(i+limit, len(runes))]))
			}
			continue
		}
		candidate := strings.TrimSpace(current + " " + piece)
		if current != "" && utf8.RuneCountInString(candidate) > limit {
			chunks = append(chunks, current)
			current = piece
		} else {
			current = candidate
		}
	}
	if current != "" {
		chunks = append(chunks, current)
	}
	return chunks
}

// bundles groups audio chunk files under TargetBytes without mixing file extensions.
func bundles(paths []string, profile Delivery) ([][]string, error) {
	var groups [][]string
	var current []string
	size, suffix := 0, ""
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		n, ext := int(info.Size()), strings.ToLower(filepath.Ext(p))
		if len(current) > 0 && (size+n > profile.TargetBytes || ext != suffix) {
			groups = append(groups, current)
			current, size = nil, 0
		}
		current = append(current, p)
		size, suffix = size+n, ext
	}
	if len(current) > 0 {
		groups = append(groups, current)
	}
	return groups, nil
}

// join concatenates encoded audio chunks into output with ffmpeg, returning empty if ffmpeg is unavailable or fails.
func (j *Job) join(ctx context.Context, paths []string, output string, bubble bool) (string, error) {
	if len(paths) == 1 {
		if absolute(paths[0]) != absolute(output) {
			data, err := os.ReadFile(paths[0])
			if err != nil {
				return "", err
			}
			if err := os.WriteFile(output, data, 0o666); err != nil {
				return "", err
			}
		}
		return output, nil
	}
	ffmpeg := j.FFmpeg(ctx)
	if ffmpeg == "" {
		return "", nil
	}
	if err := os.MkdirAll(filepath.Dir(output), 0o777); err != nil {
		return "", err
	}
	name := filepath.Base(output)
	list := filepath.Join(filepath.Dir(output), "."+name+"."+strs.Random(16)+".concat.txt")
	work := filepath.Join(filepath.Dir(output), "."+strings.TrimSuffix(name, filepath.Ext(name))+"."+strs.Random(16)+".combining"+filepath.Ext(name))
	defer os.Remove(list)
	defer os.Remove(work)
	var entries strings.Builder
	mp3 := true
	for _, p := range paths {
		entries.WriteString("file ")
		entries.WriteString(strs.Quote(absolute(p)))
		entries.WriteByte('\n')
		mp3 = mp3 && strings.ToLower(filepath.Ext(p)) == ".mp3"
	}
	if err := os.WriteFile(list, []byte(entries.String()), 0o666); err != nil {
		log.Warn().Msg("ffmpeg audio combine failed: " + err.Error())
		return "", nil
	}
	argv := []string{ffmpeg, "-y", "-loglevel", "error", "-f", "concat", "-safe", "0", "-i", list, "-vn"}
	switch suffix := strings.ToLower(filepath.Ext(output)); {
	case bubble || suffix == ".ogg" || suffix == ".opus":
		argv = append(argv, "-c:a", "libopus", "-ac", "1", "-b:a", "64k", "-vbr", "off")
	case suffix == ".mp3" && mp3:
		argv = append(argv, "-c:a", "copy")
	}
	captured, err := Run(ctx, append(argv, work), 120*time.Second, j.Environ(nil))
	if err != nil {
		log.Warn().Msg("ffmpeg audio combine failed: " + strs.Head(Detail(captured, err), 500))
		return "", nil
	}
	if info, err := os.Stat(work); err != nil || info.Size() == 0 {
		log.Warn().Msg("An ffmpeg audio combine did not produce any audio")
		return "", nil
	}
	if err := os.Rename(work, output); err != nil {
		log.Warn().Msg("ffmpeg audio combine failed: " + err.Error())
		return "", nil
	}
	return output, nil
}

// pack merges encoded chunks into as few files under profile.MaxFileBytes as ffmpeg concatenation allows.
func (j *Job) pack(ctx context.Context, paths []string, base string, profile Delivery, bubble bool) ([]string, bool, error) {
	if len(paths) == 0 {
		return nil, false, Misconfigured("No final-encoded TTS audio chunks")
	}
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return nil, false, err
		}
		if int(info.Size()) > profile.MaxFileBytes {
			return nil, false, Misconfigured(fmt.Sprintf("Final-encoded TTS chunk exceeds %s delivery limit (%d > %d bytes): %s", profile.Platform, info.Size(),
				profile.MaxFileBytes, p))
		}
	}
	stem, ext := strings.TrimSuffix(filepath.Base(base), filepath.Ext(base)), filepath.Ext(base)
	var scratch []string
	joined, index := false, 0
	var emit func(group []string) ([]string, error)
	emit = func(group []string) ([]string, error) {
		if len(group) == 1 {
			return group, nil
		}
		index++
		out := filepath.Join(filepath.Dir(base), fmt.Sprintf(".%s.delivery%03d.%s%s", stem, index, strs.Random(16), ext))
		combined, err := j.join(ctx, group, out, bubble)
		if err != nil {
			return nil, err
		}
		if combined == "" {
			return group, nil
		}
		scratch = append(scratch, combined)
		info, err := os.Stat(combined)
		if err != nil {
			return nil, err
		}
		if int(info.Size()) <= profile.MaxFileBytes {
			joined = true
			return []string{combined}, nil
		}
		os.Remove(combined)
		half := max(1, len(group)/2)
		left, err := emit(group[:half])
		if err != nil {
			return nil, err
		}
		right, err := emit(group[half:])
		return append(left, right...), err
	}
	groups, err := bundles(paths, profile)
	if err != nil {
		return nil, false, err
	}
	var packed []string
	for _, g := range groups {
		files, err := emit(g)
		if err != nil {
			return nil, false, err
		}
		packed = append(packed, files...)
	}
	var final []string
	defer func() {
		for _, s := range scratch {
			if !strs.Set(final...)[s] {
				os.Remove(s)
			}
		}
	}()
	for i, source := range packed {
		destination := base
		if len(packed) > 1 {
			destination = filepath.Join(filepath.Dir(base), fmt.Sprintf("%s.part%02d%s", stem, i+1, cmp.Or(filepath.Ext(source), ext)))
		}
		if absolute(source) != absolute(destination) {
			if err := os.Rename(source, destination); err != nil {
				return nil, false, err
			}
		}
		info, err := os.Stat(destination)
		if err != nil {
			return nil, false, err
		}
		if int(info.Size()) > profile.MaxFileBytes {
			return nil, false, Misconfigured(fmt.Sprintf("Final TTS deliverable exceeds %s delivery limit: %s", profile.Platform, destination))
		}
		final = append(final, destination)
	}
	return final, joined, nil
}

// leases tracks active warm leases, in-flight direct TTS calls, and schedules model release after idle.
type leases struct {
	mu     sync.Mutex
	held   map[string]bool
	direct int
	// Names of the voices that warmed up or synthesized since the last release, which is what the release has to undo: Automatic
	// and a changed setting both leave a voice loaded that the profile does not name
	spoke      map[string]bool
	timer      *time.Timer
	generation int
}

// used records that the voice named name warmed up or synthesized, so the next release runs its Release hook.
func (s *Speech) used(name string) {
	s.leases.mu.Lock()
	s.mark(name)
	s.leases.mu.Unlock()
}

// mark records name as used. Caller locks s.leases.mu.
func (s *Speech) mark(name string) {
	if s.leases.spoke == nil {
		s.leases.spoke = map[string]bool{}
	}
	s.leases.spoke[name] = true
}

// beginDirect counts one direct synthesis by the voice named name as in flight, which holds off the release.
func (s *Speech) beginDirect(name string) {
	s.leases.mu.Lock()
	s.cancelUnload()
	s.leases.direct++
	s.mark(name)
	s.leases.mu.Unlock()
}

func (s *Speech) endDirect(ctx context.Context, job *Job) {
	s.leases.mu.Lock()
	defer s.leases.mu.Unlock()
	if s.leases.direct > 0 {
		s.leases.direct--
	}
	if s.leases.direct == 0 && len(s.leases.held) == 0 {
		s.scheduleUnload(ctx, job)
	}
}

// Acquire preloads the configured voice and keeps it warm until all active leases are released. It returns the warm-up outcome and the
// number of leases held when the lease was taken.
func (s *Speech) Acquire(ctx context.Context, job *Job, lease string) (Warmed, int) {
	s.leases.mu.Lock()
	s.cancelUnload()
	if s.leases.held == nil {
		s.leases.held = map[string]bool{}
	}
	s.leases.held[lease] = true
	holders := len(s.leases.held)
	s.leases.mu.Unlock()
	warmed := s.warmVoice(ctx, job)
	s.leases.mu.Lock()
	defer s.leases.mu.Unlock()
	if len(s.leases.held) == 0 && s.leases.direct == 0 {
		s.scheduleUnload(ctx, job)
	}
	return warmed, holders
}

// Drop releases lease, starts the keep-warm timer once no active leases remain, and returns the number of leases still held. Dropping a
// lease that was never taken changes nothing.
func (s *Speech) Drop(ctx context.Context, job *Job, lease string) int {
	s.leases.mu.Lock()
	defer s.leases.mu.Unlock()
	held := s.leases.held[lease]
	delete(s.leases.held, lease)
	if held && len(s.leases.held) == 0 && s.leases.direct == 0 {
		s.scheduleUnload(ctx, job)
	}
	return len(s.leases.held)
}

func (s *Speech) cancelUnload() {
	s.leases.generation++
	if s.leases.timer != nil {
		s.leases.timer.Stop()
		s.leases.timer = nil
	}
}

// scheduleUnload schedules voice release after the configured keep-warm window, or immediately if zero. Caller locks s.leases.mu.
func (s *Speech) scheduleUnload(ctx context.Context, job *Job) {
	s.cancelUnload()
	window := job.Config.GetDuration(speechconfig.KeepWarm)
	if window <= 0 {
		s.release(context.WithoutCancel(ctx), job)
		return
	}
	generation := s.leases.generation
	bound := context.WithoutCancel(ctx)
	s.leases.timer = time.AfterFunc(window, func() {
		s.leases.mu.Lock()
		defer s.leases.mu.Unlock()
		if generation != s.leases.generation || len(s.leases.held) > 0 || s.leases.direct > 0 {
			return
		}
		s.leases.timer = nil
		s.release(bound, job)
	})
}

// release invokes Release hooks on resident voices, on the voice tts.provider names and on every voice that warmed up or synthesized
// since the last release. Caller locks s.leases.mu.
func (s *Speech) release(ctx context.Context, job *Job) {
	chosen, spoke := job.chosenVoice(), s.leases.spoke
	s.leases.spoke = nil
	released := map[string]bool{}
	for _, voice := range s.Voices(job.Config) {
		if voice.Release == nil || released[voice.Name] || !voice.Resident && voice.Name != chosen && !spoke[voice.Name] {
			continue
		}
		released[voice.Name] = true
		if err := voice.Release(ctx, job); err != nil {
			log.Debug().Msgf("[TTS] release hook for %s failed: %s", voice.Name, err)
		}
	}
}
