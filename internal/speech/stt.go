package speech

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	speechpackages "github.com/lotekrelay/icebath/v2/internal/speech/packages"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// None is the recognizer name returned when no recognizer is available.
const None = "none"

// Supported audio file extensions for transcription.
var audioFormats = []string{".aac", ".caf", ".flac", ".m4a", ".mp3", ".mp4", ".mpeg", ".mpga", ".oga", ".ogg", ".opus", ".wav", ".webm"}

// UploadCap is the default maximum upload size (25 MB) for cloud services without an explicit limit.
const UploadCap = 25 << 20

// sttPlace is the slash command that shows the speech-to-text settings, named in STT configuration error messages.
const sttPlace = "/settings " + speechconfig.STT

// Recognition describes the active speech-to-text recognizer and its readiness state.
type Recognition struct {
	// Effective recognizer name (configured, fallback, auto-selected, or None).
	Name string
	// Configured stt.provider value, or empty for Automatic.
	Chosen string
	// Resolved Recognizer metadata (zero value if unknown).
	Recognizer Recognizer
	// Readiness status of the resolved recognizer.
	Standing Standing
	// Blocking prerequisite when speech-to-text cannot run, or nil if ready.
	Hindrance *Hindrance
}

// Recognition resolves the active speech-to-text recognizer and any blocking prerequisite for the profile.
func (j *Job) Recognition(ctx context.Context) Recognition {
	r := j.recognition(ctx)
	if !j.Config.GetBool(speechconfig.STTEnabled) {
		r.Hindrance = &Hindrance{Cause: "Transcribe is off", Lack: LacksSwitch}
	}
	return r
}

func (j *Job) recognition(ctx context.Context) Recognition {
	chosen := j.chosenRecognizer()
	if chosen != "" {
		recognizer, ok := j.Speech.Recognizer(j.Config, chosen)
		if !ok {
			return Recognition{Name: chosen, Chosen: chosen, Standing: Standing{State: CantRun}, Hindrance: &Hindrance{
				Cause: "no speech to text service is named " + chosen, Lack: LacksService, Service: chosen}}
		}
		standing := j.RecognizerStanding(ctx, recognizer)
		if standing.Hindrance == nil {
			return Recognition{Name: chosen, Chosen: chosen, Recognizer: recognizer, Standing: standing}
		}
		if recognizer.Fallback {
			if fallback, instead, ok := j.standIn(ctx, recognizer.Name); ok {
				log.Info().Msg(recognizer.label() + " is unavailable, so " + fallback.label() + " transcribes instead")
				return Recognition{Name: fallback.Name, Chosen: chosen, Recognizer: fallback, Standing: instead}
			}
		}
		log.Warn().Msg(cmp.Or(recognizer.Warning,
			fmt.Sprintf("STT provider '%s' configured but unavailable: %s", chosen, cmp.Or(standing.Missing, standing.Hindrance.Cause))))
		return Recognition{Name: chosen, Chosen: chosen, Recognizer: recognizer, Standing: standing, Hindrance: standing.Hindrance}
	}
	if recognizer, standing, ok := j.Automatic(ctx); ok {
		if recognizer.Cloud {
			log.Info().Msg("No local STT available, using " + cmp.Or(recognizer.Detected, recognizer.label()))
		}
		return Recognition{Name: recognizer.Name, Recognizer: recognizer, Standing: standing}
	}
	return Recognition{Name: None, Hindrance: &Hindrance{Cause: "no speech to text service is ready", Lack: LacksService}}
}

// standIn returns the highest-ranked ready recognizer on this computer other than the one named name, which transcribes when that one is
// selected but unavailable.
func (j *Job) standIn(ctx context.Context, name string) (Recognizer, Standing, bool) {
	ranked := slices.DeleteFunc(j.Speech.Recognizers(j.Config), func(r Recognizer) bool { return r.Rank == 0 || !r.Local || r.Name == name })
	slices.SortStableFunc(ranked, func(a, b Recognizer) int { return a.Rank - b.Rank })
	for _, recognizer := range ranked {
		if standing := j.RecognizerStanding(ctx, recognizer); standing.Hindrance == nil {
			return recognizer, standing, true
		}
	}
	return Recognizer{}, Standing{}, false
}

// Automatic selects the highest-ranked ready recognizer (local engines before cloud services).
func (j *Job) Automatic(ctx context.Context) (Recognizer, Standing, bool) {
	ranked := slices.DeleteFunc(j.Speech.Recognizers(j.Config), func(r Recognizer) bool { return r.Rank == 0 })
	slices.SortStableFunc(ranked, func(a, b Recognizer) int { return a.Rank - b.Rank })
	for _, recognizer := range ranked {
		if standing := j.RecognizerStanding(ctx, recognizer); standing.Hindrance == nil {
			return recognizer, standing, true
		}
	}
	return Recognizer{}, Standing{}, false
}

// Recognizing returns the active recognizer name, or None if unavailable.
func (j *Job) Recognizing(ctx context.Context) string {
	if r := j.Recognition(ctx); r.Hindrance == nil {
		return r.Name
	}
	return None
}

// chosenRecognizer returns the configured stt.provider, treating session-level "local" overrides over profile "auto" as Automatic.
func (j *Job) chosenRecognizer() string {
	chosen := Chosen(j.Config, speechconfig.STTProvider)
	switch {
	case chosen == speechconfig.AutoRecognizer:
		return ""
	case chosen == speechconfig.LocalRecognizer && Chosen(j.Config.With(nil), speechconfig.STTProvider) == speechconfig.AutoRecognizer:
		return ""
	}
	return chosen
}

// label returns the recognizer's short display name.
func (r Recognizer) label() string {
	return cmp.Or(r.Label, r.Title)
}

// Label returns the short display name of the active recognizer for logging, or empty if none.
func (r Recognition) Label() string {
	if r.Recognizer.Name == "" {
		return ""
	}
	return r.Recognizer.label()
}

// failure formats a blocking Hindrance into an actionable Transcript error.
func (h *Hindrance) failure() Transcript {
	return Failure(strings.TrimSpace(h.Sentence() + " " + h.Remedy(sttPlace)))
}

// Transcribe transcribes path using the active recognizer, handling SILK decoding, CAF conversion,
// cloud silence trimming, and oversized file splitting.
func (j *Job) Transcribe(ctx context.Context, path, model, source string) Transcript {
	if j.Unreadable != nil {
		if reason := j.Unreadable(path); reason != "" {
			return Failure(reason)
		}
	}
	silk := strings.ToLower(filepath.Ext(path)) == ".silk"
	if failure, ok := sourceFile(path, silk); !ok {
		return failure
	}
	if silk {
		decoded, cleanup, failure := j.silk(ctx, path)
		if decoded == "" {
			return failure
		}
		defer os.RemoveAll(cleanup)
		path = decoded
	}
	if failure, ok := audioFile(path); !ok {
		return failure
	}
	recognition := j.Recognition(ctx)
	if h := recognition.Hindrance; h != nil {
		failure := h.failure()
		failure.Provider = recognition.Chosen
		if h.Lack == LacksService && recognition.Chosen != "" {
			failure.Kind = "provider_not_registered"
		}
		return failure
	}
	recognizer := recognition.Recognizer
	if !recognizer.Local && strings.ToLower(filepath.Ext(path)) == ".caf" {
		work, err := os.MkdirTemp(j.Scratch(), "icebath-caf-")
		if err != nil {
			return Failure(err.Error())
		}
		defer os.RemoveAll(work)
		if path = j.caf(ctx, path, work); path == "" {
			return Failure("Failed to convert CAF recording to WAV.")
		}
	}
	if recognizer.Cloud {
		if trimmed := j.trim(ctx, path); trimmed != "" {
			defer os.RemoveAll(filepath.Dir(trimmed))
			path = trimmed
		}
	}
	hints := j.hints(ctx, recognizer, path, model, source)
	if recognizer.Local {
		return recognizer.Transcribe(ctx, j, path, hints)
	}
	// Enforce upload limits, defaulting to 25 MB when the service omits a limit.
	limit := j.uploadLimit(ctx, recognizer, hints.Model)
	if j.over(ctx, path, limit) {
		return j.oversized(ctx, path, limit, func(part string) Transcript { return recognizer.Transcribe(ctx, j, part, hints) })
	}
	t := recognizer.Transcribe(ctx, j, path, hints)
	// Retry split into chunks if the service rejection teaches a smaller upload cap.
	if !t.Success {
		if taught := j.uploadLimit(ctx, recognizer, hints.Model); taught != limit && j.over(ctx, path, taught) {
			log.Info().Msgf("%s rejected upload with a smaller limit; splitting and retrying", recognizer.Name)
			return j.oversized(ctx, path, taught, func(part string) Transcript { return recognizer.Transcribe(ctx, j, part, hints) })
		}
	}
	return t
}

// uploadLimit resolves upload caps from learned refusals, recognizer metadata, and the 25 MB default.
func (j *Job) uploadLimit(ctx context.Context, recognizer Recognizer, model string) Limit {
	limit := Limit{}
	if recognizer.Limit != nil {
		limit = recognizer.Limit(ctx, j, model)
	}
	learned := j.Learned(recognizer.Name, model)
	if learned.Bytes > 0 {
		limit.Bytes = learned.Bytes
	}
	if learned.Seconds > 0 {
		limit.Seconds = learned.Seconds
	}
	if learned.Prompt > 0 {
		limit.Prompt = learned.Prompt
	}
	if limit.Bytes <= 0 {
		limit.Bytes = UploadCap
	}
	return limit
}

// Recording transcribes a voice recording, normalizing empty, silence-filtered, and hallucinated results to NoSpeech/Filtered.
func (j *Job) Recording(ctx context.Context, path string) Transcript {
	return j.Spoken(j.Transcribe(ctx, path, "", "voice_mode"))
}

// Spoken settles a transcript of live speech, also treating a known silence hallucination as filtered. A configured stop phrase always
// survives, because short stop phrases such as "bye" overlap the hallucination list.
func (j *Job) Spoken(t Transcript) Transcript {
	if t.Success && strings.TrimSpace(t.Text) != "" && Hallucinated(t.Text) && !StopPhrase(StopPhrases(j.Config), t.Text) {
		log.Info().Msgf("Filtered silence hallucination: %q", t.Text)
		t.Filtered = true
	}
	return j.Settle(t)
}

// Settle normalizes empty or silence-filtered transcripts.
func (j *Job) Settle(t Transcript) Transcript {
	if t.Filtered {
		return Transcript{Success: true, Filtered: true, Provider: t.Provider}
	}
	if t.Success && strings.TrimSpace(t.Text) == "" {
		return Transcript{Success: true, NoSpeech: true, Provider: t.Provider}
	}
	if t.NoSpeech {
		return Transcript{Success: true, NoSpeech: true, Provider: t.Provider}
	}
	return t
}

// model resolves the transcription model from call hints and recognizer settings.
func (j *Job) model(recognizer Recognizer, model string) string {
	if recognizer.Model != nil {
		return recognizer.Model(j, model)
	}
	return model
}

// hinted converts a non-empty string to a pointer for pre_transcription hooks.
func hinted(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// language returns the recognizer-specific language setting, or stt.language.
func (j *Job) language(recognizer Recognizer) string {
	if recognizer.Language == nil {
		return j.Text(speechconfig.Language, "")
	}
	return strings.TrimSpace(recognizer.Language(j))
}

// prompt returns the recognizer-specific prompt hint, or stt.prompt.
func (j *Job) prompt(recognizer Recognizer) string {
	if recognizer.Prompt == nil {
		return j.Text(speechconfig.Prompt, "")
	}
	return strings.TrimSpace(recognizer.Prompt(j))
}

// hints resolves model, language, and prompt through pre_transcription hooks and truncates the prompt to any model cap.
func (j *Job) hints(ctx context.Context, recognizer Recognizer, path, model, source string) Hints {
	prompt, language := j.prompt(recognizer), j.language(recognizer)
	own := ""
	if recognizer.Language != nil {
		own = strings.TrimSpace(recognizer.Language(j))
	}
	if j.Speech.hooks != nil {
		var hooked string
		model, hooked, prompt = j.Speech.hooks.Transcribe(ctx, j.Config, hooks.Transcription{File: path, Provider: recognizer.Name, Model: hinted(model),
			Language: hinted(own), Prompt: hinted(prompt), Source: hinted(source)})
		language = cmp.Or(strings.TrimSpace(hooked), language)
	}
	hints := Hints{Model: j.model(recognizer, model), Language: language, Prompt: prompt}
	return j.cutPrompt(ctx, recognizer, hints)
}

// cutPrompt truncates hints.Prompt to the trailing character limit accepted by the model.
func (j *Job) cutPrompt(ctx context.Context, recognizer Recognizer, hints Hints) Hints {
	if hints.Prompt == "" || recognizer.Local && recognizer.Limit == nil {
		return hints
	}
	most := j.uploadLimit(ctx, recognizer, hints.Model).Prompt
	if runes := []rune(hints.Prompt); most > 0 && len(runes) > most {
		log.Warn().Msgf("Transcription prompt has %d characters, and %s only accepts the trailing %d with %s; truncating.",
			len(runes), recognizer.Name, most, cmp.Or(hints.Model, "default model"))
		hints.Prompt = string(runes[len(runes)-most:])
	}
	return hints
}

// sourceFile validates that path is an existing regular non-symlink file within UploadCap when capped is true.
func sourceFile(path string, capped bool) (Transcript, bool) {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return Failure(path + " is a symlink; symlinks are not read."), false
	}
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return Failure("Audio file not found: " + path), false
	case !info.Mode().IsRegular():
		return Failure(path + " is not a regular file."), false
	case capped && info.Size() > UploadCap:
		return Failure(fmt.Sprintf("Audio file is %s, exceeding the %s limit.", strs.Size(float64(info.Size())), strs.Size(UploadCap))), false
	}
	return Transcript{}, true
}

// audioFile validates that path is a regular file with a supported audio extension.
func audioFile(path string) (Transcript, bool) {
	if failure, ok := sourceFile(path, false); !ok {
		return failure, false
	}
	if ext := filepath.Ext(path); !slices.Contains(audioFormats, strings.ToLower(ext)) {
		return Failure(fmt.Sprintf("Unsupported audio format (%s). Supported types: %s.", cmp.Or(ext, "no extension"), strings.Join(audioFormats, ", "))), false
	}
	return Transcript{}, true
}

// Python script decoding SILK audio to WAV via pilk, reporting errors as JSON.
const silkScript = `import json, sys
try:
    import pilk
    pilk.silk_to_wav(sys.argv[1], sys.argv[2], rate=int(sys.argv[3]))
except BaseException as exc:
    sys.stdout.write(json.dumps({"error": str(exc)}))
    sys.exit(1)
`

// SilkToWAV decodes a QQ or WeChat SILK voice note to WAV at rate using pilk.
func (j *Job) SilkToWAV(ctx context.Context, source, output string, rate int) error {
	python, ok := j.Speech.packages.ExtraPython(speechpackages.Silk)
	if !ok {
		return Misconfigured("SILK reader is not installed. " + j.Speech.packages.InstallHint(speechpackages.Silk))
	}
	captured, err := Run(ctx, []string{python, "-I", "-c", silkScript, source, output, strconv.Itoa(rate)}, 300*time.Second, j.Environ(nil))
	if err != nil && captured != nil {
		var reply struct {
			Error string `json:"error"`
		}
		if json.Unmarshal([]byte(captured.Stdout), &reply) == nil && reply.Error != "" {
			return fmt.Errorf("%s", reply.Error)
		}
	}
	return err
}

// silk decodes a SILK file into a temporary directory, returning the WAV path and cleanup directory.
func (j *Job) silk(ctx context.Context, path string) (string, string, Transcript) {
	if _, ok := j.Speech.packages.ExtraPython(speechpackages.Silk); !ok {
		return "", "", Failure("SILK voice notes from WeChat and QQ need the SILK reader, which is not installed. " +
			j.Speech.packages.InstallHint(speechpackages.Silk))
	}
	dir, err := os.MkdirTemp(j.Scratch(), "icebath-silk-")
	if err != nil {
		return "", "", Failure("Failed to convert SILK voice note to WAV: " + strings.TrimSuffix(err.Error(), ".") + ".")
	}
	decoded := filepath.Join(dir, strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))+".wav")
	err = j.SilkToWAV(ctx, path, decoded, 24000)
	if info, serr := os.Stat(decoded); err == nil && (serr != nil || !info.Mode().IsRegular() || info.Size() == 0) {
		err = fmt.Errorf("pilk did not produce a readable WAV file")
	}
	if err != nil {
		os.RemoveAll(dir)
		log.Error().Msgf("Failed to convert .silk audio %s: %v", path, err)
		return "", "", Failure("Failed to convert SILK voice note to WAV: " + strings.TrimSuffix(err.Error(), ".") + ".")
	}
	return decoded, dir, Transcript{}
}

// caf converts an Apple CAF recording to WAV in work using ffmpeg or afconvert, returning empty on failure.
func (j *Job) caf(ctx context.Context, path, work string) string {
	wav := filepath.Join(work, strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))+".wav")
	var tries [][]string
	if ffmpeg := j.FFmpeg(ctx); ffmpeg != "" {
		tries = append(tries, []string{ffmpeg, "-y", "-i", path, wav})
	}
	if afconvert := j.Which("afconvert"); afconvert != "" {
		tries = append(tries, []string{afconvert, path, wav, "-d", "LEI16", "-f", "WAVE"})
	}
	for _, argv := range tries {
		if _, err := Run(ctx, argv, 300*time.Second, j.Environ(nil)); err == nil {
			return wav
		} else {
			log.Warn().Msgf("%s CAF to WAV failed for %s: %v", filepath.Base(argv[0]), path, err)
		}
	}
	return ""
}

// ffmpeg encoding flags for compact 16 kHz mono AAC uploads.
var uploadEncode = []string{"-vn", "-ac", "1", "-ar", "16000", "-c:a", "aac", "-b:a", "32k", "-movflags", "+faststart"}

// encode transcodes path to output with an optional ffmpeg audio filter.
func (j *Job) encode(ctx context.Context, path, output, filter string) error {
	ffmpeg := j.FFmpeg(ctx)
	if ffmpeg == "" {
		return fmt.Errorf("ffmpeg is not installed")
	}
	argv := []string{ffmpeg, "-y", "-i", path}
	if filter != "" {
		argv = append(argv, "-af", filter)
	}
	captured, err := Run(ctx, append(append(argv, uploadEncode...), output), 120*time.Second, j.Environ(nil))
	if err != nil {
		return fmt.Errorf("%s", Detail(captured, err))
	}
	return nil
}

// Compact transcodes audio into a 16 kHz mono m4a file inside work, returning the path or an error reason.
func (j *Job) Compact(ctx context.Context, path, work string) (string, string) {
	if j.FFmpeg(ctx) == "" {
		return "", "audio needs transcoding for the STT API, but ffmpeg was not found"
	}
	output := filepath.Join(work, cmp.Or(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)), "audio")+"-stt.m4a")
	if err := j.encode(ctx, path, output, ""); err != nil {
		log.Error().Msgf("ffmpeg STT transcode failed for %s: %s", path, err)
		return "", "failed to transcode audio for the STT API: " + err.Error()
	}
	return output, ""
}

// Silence-trimming thresholds for cloud STT uploads.
const (
	trimLeast        = 12.0
	trimLeastResult  = 0.3
	trimLeastSavings = 0.10
)

// trim creates a silence-trimmed copy in a temporary directory for cloud uploads, or returns empty to upload the original.
// When non-empty, the caller is responsible for removing the parent directory of the returned path.
func (j *Job) trim(ctx context.Context, path string) string {
	if !j.Config.GetBool(speechconfig.TrimSilence) {
		return ""
	}
	if j.FFmpeg(ctx) == "" {
		log.Debug().Msg("Cloud STT silence trim skipped: ffmpeg not found")
		return ""
	}
	original, ok := j.Duration(ctx, path)
	if !ok || original <= 0 {
		log.Debug().Msg("Cloud STT silence trim skipped: could not probe " + path)
		return ""
	}
	name := filepath.Base(path)
	if original < trimLeast {
		log.Debug().Msgf("Cloud STT silence trim skipped for %s: %.1fs is below the %.0fs gate", name, original, trimLeast)
		return ""
	}
	// Convert duration padding to fractional seconds for the ffmpeg silenceremove filter.
	padding := j.Config.GetDuration(speechconfig.TrimKeep) / time.Millisecond
	threshold, keep := j.Config.GetInt(speechconfig.TrimThreshold), float64(padding)/1000
	kept := strconv.FormatFloat(keep, 'f', -1, 64)
	filter := fmt.Sprintf("silenceremove=start_periods=1:start_threshold=%ddB:start_silence=%s:stop_periods=-1:stop_threshold=%ddB:stop_silence=%s",
		threshold, kept, threshold, kept)
	work, err := os.MkdirTemp(j.Scratch(), "icebath-stt-trim-")
	if err != nil {
		return ""
	}
	trimmed := filepath.Join(work, cmp.Or(strings.TrimSuffix(name, filepath.Ext(name)), "audio")+"-trimmed.m4a")
	if err := j.encode(ctx, path, trimmed, filter); err != nil {
		log.Debug().Msgf("Cloud STT silence trim failed for %s: %v", path, err)
		os.RemoveAll(work)
		return ""
	}
	result, _ := j.Duration(ctx, trimmed)
	switch {
	case result == 0 || result < math.Max(trimLeastResult, 2*keep):
		log.Debug().Msgf("Cloud STT silence trim discarded for %s: trimmed result ~empty (%.2fs)", name, result)
	case result > original*(1-trimLeastSavings):
		log.Debug().
			Msgf("Cloud STT silence trim discarded for %s: saves <%.0f%% (%.1fs -> %.1fs)", name, trimLeastSavings*100, original, result)
	default:
		log.Info().Msgf("Trimmed silence from %s before cloud STT upload (%.1fs -> %.1fs, -%d%%)", name, original, result,
			int(math.RoundToEven((1-result/original)*100)))
		return trimmed
	}
	os.RemoveAll(work)
	return ""
}

func size(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// fits reports whether path meets byte and duration limits (unknown duration is deferred to the service).
func fits(path string, limit Limit, seconds float64, known bool) bool {
	if size(path) > limit.Bytes {
		return false
	}
	return limit.Seconds == 0 || !known || seconds <= limit.Seconds
}

// over reports whether path exceeds the byte limit or measurable duration limit.
func (j *Job) over(ctx context.Context, path string, limit Limit) bool {
	if size(path) > limit.Bytes {
		return true
	}
	if limit.Seconds == 0 {
		return false
	}
	seconds, known := j.Duration(ctx, path)
	return !fits(path, limit, seconds, known)
}

func tooLarge(path string, limit Limit, reason string) Transcript {
	return Failure(fmt.Sprintf("File is %s, exceeding the %s limit, and could not be split: %s.", strs.Size(float64(size(path))), strs.Size(float64(limit.Bytes)), strings.TrimSuffix(reason, ".")))
}

// ffmpeg silencedetect report lines giving where each silence starts and ends, in seconds.
var (
	silenceStart = compiled(`silence_start: (-?[\d.]+)`)
	silenceEnd   = compiled(`silence_end: ([\d.]+)`)
)

// pauses detects silence midpoints in path via ffmpeg, returning nil on failure.
func (j *Job) pauses(ctx context.Context, path string) []float64 {
	captured, err := Run(ctx, []string{j.FFmpeg(ctx), "-hide_banner", "-nostats", "-i", path, "-af", "silencedetect=noise=-35dB:d=0.4", "-f", "null", "-"},
		300*time.Second, j.Environ(nil))
	if err != nil {
		log.Debug().Msgf("silencedetect failed for %s: %v", path, err)
		return nil
	}
	return midpoints(captured.Stderr)
}

// midpoints pairs the silence starts and ends of an ffmpeg silencedetect report and returns the middle of each silence, counting a
// silence that starts before the audio from zero.
func midpoints(report string) []float64 {
	times := func(re *regexp.Regexp) []float64 {
		var out []float64
		for _, m := range re.FindAllStringSubmatch(report, -1) {
			if t, err := strconv.ParseFloat(m[1], 64); err == nil {
				out = append(out, t)
			}
		}
		return out
	}
	starts, ends := times(silenceStart()), times(silenceEnd())
	var middles []float64
	for i := 0; i < len(starts) && i < len(ends); i++ {
		middles = append(middles, (math.Max(starts[i], 0)+ends[i])/2)
	}
	return middles
}

// cuts computes split timestamps under target duration, preferring the latest silence midpoint within a lookback window.
func cuts(duration, target float64, pauses []float64) []float64 {
	var out []float64
	position, lookback := 0.0, math.Min(60, target/4)
	for duration-position > target {
		ideal := position + target
		best, found := 0.0, false
		for _, p := range pauses {
			if ideal-lookback <= p && p <= ideal && p > position && (!found || p > best) {
				best, found = p, true
			}
		}
		if found {
			position = best
		} else {
			position = ideal
		}
		out = append(out, position)
	}
	return out
}

// oversized shrinks an audio file via compact re-encoding or silence-based splitting, transcribing each segment sequentially.
func (j *Job) oversized(ctx context.Context, path string, limit Limit, transcribe func(part string) Transcript) Transcript {
	if j.FFmpeg(ctx) == "" {
		return tooLarge(path, limit, "ffmpeg was not found")
	}
	work, err := os.MkdirTemp(j.Scratch(), "icebath-stt-split-")
	if err != nil {
		return Failure(err.Error())
	}
	defer os.RemoveAll(work)
	compact, failure := j.Compact(ctx, path, work)
	if compact == "" {
		return tooLarge(path, limit, cmp.Or(failure, "re-encoding did not produce a file"))
	}
	duration, known := j.Duration(ctx, compact)
	if fits(compact, limit, duration, known) {
		log.Info().
			Msgf("Re-encoded oversized audio %s to %.1fMB for a single STT upload", filepath.Base(path), float64(size(compact))/(1<<20))
		return transcribe(compact)
	}
	if !known || duration == 0 {
		return tooLarge(path, limit, "duration could not be determined")
	}
	target := float64(limit.Bytes) * 0.9 * duration / float64(size(compact))
	if limit.Seconds > 0 {
		target = math.Min(target, limit.Seconds*0.9)
	}
	marks := cuts(duration, target, j.pauses(ctx, compact))
	times := make([]string, len(marks))
	for i, t := range marks {
		times[i] = fmt.Sprintf("%.3f", t)
	}
	argv := []string{j.FFmpeg(ctx), "-y", "-loglevel", "error", "-i", compact, "-vn", "-c", "copy", "-f", "segment", "-segment_times", strings.Join(times, ","),
		"-reset_timestamps", "1", filepath.Join(work, "part%03d.m4a")}
	if captured, err := Run(ctx, argv, 300*time.Second, j.Environ(nil)); err != nil {
		return tooLarge(path, limit, Detail(captured, err))
	}
	parts, _ := filepath.Glob(filepath.Join(work, "part*"))
	slices.Sort(parts)
	log.Info().Msgf("Transcribing %s (%.0fs) in %d segments of <= %.0fs", filepath.Base(path), duration, len(parts), math.Ceil(target))
	var texts []string
	provider := ""
	for i, part := range parts {
		result := transcribe(part)
		provider = cmp.Or(result.Provider, provider)
		if result.NoSpeech {
			continue
		}
		if !result.Success {
			return Transcript{Error: fmt.Sprintf("Segment %d/%d failed: %s", i+1, len(parts), cmp.Or(result.Error, "unknown error")), Provider: provider}
		}
		if text := strings.TrimSpace(result.Text); text != "" && !result.Filtered && !Hallucinated(text) {
			texts = append(texts, text)
		}
	}
	if len(texts) == 0 {
		return Transcript{Error: "Transcription returned an empty transcript", NoSpeech: true, Provider: provider}
	}
	return Transcript{Success: true, Text: strings.Join(texts, " "), Provider: provider, Segments: len(parts)}
}

// Listen opens a live transcription session with the active recognizer, or returns nil if streaming is disabled or unsupported.
func (j *Job) Listen(ctx context.Context, partial func(string)) (Live, string, error) {
	if !j.Config.GetBool(speechconfig.Streaming) {
		return nil, "", nil
	}
	recognition := j.Recognition(ctx)
	recognizer, name := recognition.Recognizer, recognition.Name
	if recognition.Hindrance != nil || recognizer.Local || recognizer.Live == nil {
		return nil, "", nil
	}
	// Live sessions skip pre_transcription hooks and use configured recognizer language and prompt directly.
	hints := j.cutPrompt(ctx, recognizer, Hints{Model: j.model(recognizer, ""), Language: j.language(recognizer), Prompt: j.prompt(recognizer)})
	live, err := recognizer.Live(ctx, j, hints, partial)
	if err != nil {
		log.Warn().Msgf("Live STT session for %s failed to open: %s", name, err)
		return nil, "", nil
	}
	return live, name, nil
}

// Transcribed logs completion of a transcription request.
func Transcribed(path, via, model string, text string) {
	log.Info().Msgf("Transcribed %s via %s (%s, %d chars)", filepath.Base(path), via, model, utf8.RuneCountInString(text))
}

// Decoded normalizes command transcript output to valid UTF-8 with any leading BOM removed.
func Decoded(data []byte) string {
	return strings.TrimSpace(strings.TrimPrefix(strings.ToValidUTF8(string(data), "�"), "\ufeff"))
}

// PromptIgnored logs that label does not support transcription prompt hints.
func PromptIgnored(label string) {
	log.Debug().Msg(label + " ignores transcription prompts; transcribing without a prompt.")
}
