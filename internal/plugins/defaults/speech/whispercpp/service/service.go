// A whisper program on this machine: the one stt.local_command names, otherwise the bundled whisper.cpp engine, otherwise a whisper command
// on PATH
package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/packages"
	localconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/fasterwhisper/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/whispercpp/config"
	whisperpackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/whispercpp/packages"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// native lists the formats that a local program reads directly
var native = strs.Set(".wav", ".aiff", ".aif")

// deadline is a transcription's time limit
const deadline = 300 * time.Second

// absent is a transcription's answer when there is no program to run
const absent = "No whisper program was found on this computer. Install whisper.cpp or whisper, or give its command in Settings › Voice › " +
	"Speech to text › Command."

// exitedError is a program's failed exit, with its error output, otherwise its output, otherwise its exit status
type exitedError struct{ detail string }

func (e *exitedError) Error() string { return e.detail }

func Register(registry *speech.Registry, host *packages.Packages) {
	w := &whisper{packages: host}
	registry.Register(speech.Services{Recognizing: []speech.Recognizer{{
		Name: config.Name, Title: "Local command", About: "A program you name or whisper.cpp, on this computer",
		Local: true, Rank: 2, Fallback: localconfig.Name, Label: "local command", Warning: "STT provider 'local_command' configured but unavailable",
		Instead: "Local STT command unavailable, using local faster-whisper",
		Missing: func(_ context.Context, job *speech.Job) string {
			if w.command(job).none() {
				return absent
			}
			return ""
		},
		Model:      func(job *speech.Job, model string) string { return strs.Filled(model, job.Text(config.Model, "")) },
		Language:   func(job *speech.Job) string { return job.Text(localconfig.Language, "") },
		Transcribe: w.transcribe,
		Setup:      speech.Setup{Needs: "a whisper program"},
		Choices: []speech.Choices{
			speech.Offered(config.Model, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
				return job.Rows(ctx, weights(job), false)
			}, nil),
			speech.Offered(config.VAD, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
				return job.Rows(ctx, detectors(job), false)
			}, nil),
		},
	}}})
}

type whisper struct {
	packages *packages.Packages
}

// bundled returns the bundled engine's binary, empty when it is not installed
func (w *whisper) bundled() string {
	installed, err := w.packages.Installed(whisperpackages.WhisperCpp, false)
	if err != nil || installed == nil {
		return ""
	}
	return installed.Binary
}

// managed returns the template the bundled engine runs with the model and voice detection files at their paths.
func managed(binary, model, vad string) string {
	quote := func(p string) string { return strs.Quote(filepath.ToSlash(p)) }
	return quote(binary) + " -m " + quote(model) + " -f {input_path} -l {language} -t 4 -bs 5 -bo 5 -ng -nt -otxt -of {output_dir}/transcript --vad -vm " +
		quote(vad) + " -vsd 500"
}

// command is what the service runs: the template of stt.local_command, otherwise the bundled engine's binary, otherwise a whisper program
// on PATH.
type command struct {
	own, bundled, program string
}

func (c command) none() bool { return c.own == "" && c.bundled == "" && c.program == "" }

// command returns what the service runs with the profile's settings.
func (w *whisper) command(job *speech.Job) command {
	if own := job.Text(speechconfig.LocalCommand, ""); own != "" {
		return command{own: own}
	}
	if binary := w.bundled(); binary != "" {
		return command{bundled: binary}
	}
	for _, dir := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		if candidate := filepath.Join(dir, "whisper"); fsx.Executable(candidate) {
			return command{program: candidate}
		}
	}
	return command{program: job.Which("whisper")}
}

// template returns the command template to run: the own one as set, the bundled engine with its model files downloaded on first use, or
// the whisper program on PATH, which is given a model only when one is set and otherwise runs its own default.
func (w *whisper) template(ctx context.Context, job *speech.Job, c command, language, model string) (string, error) {
	switch {
	case c.own != "":
		return c.own, nil
	case c.bundled != "":
		say := func(row speech.Row) {
			log.Info().Msgf("Downloading the whisper.cpp model file %s (%s)", row.ID, strs.Size(float64(row.Size)))
		}
		weightsFile, err := modelFile(ctx, job, model, language, say)
		if err != nil {
			return "", err
		}
		vad, err := detector(ctx, job, say)
		if err != nil {
			return "", err
		}
		return managed(c.bundled, weightsFile, vad), nil
	}
	template := strs.Quote(c.program) + " {input_path}"
	if model != "" {
		template += " --model {model}"
	}
	return template + " --output_format txt --output_dir {output_dir} --language {language}", nil
}

// A placeholder a template names that is not one of those given
type missingError struct{ name string }

func (e *missingError) Error() string { return "missing placeholder: " + e.name }

// A template with each {name} replaced by its value and doubled braces made single. A name it does not know is an error
func format(template string, values map[string]string) (string, error) {
	var out strings.Builder
	for i := 0; i < len(template); i++ {
		c := template[i]
		switch {
		case c == '{' && i+1 < len(template) && template[i+1] == '{':
			out.WriteByte('{')
			i++
		case c == '}' && i+1 < len(template) && template[i+1] == '}':
			out.WriteByte('}')
			i++
		case c == '{':
			end := strings.IndexByte(template[i:], '}')
			if end < 0 {
				return "", errors.New("Single '{' encountered in format string")
			}
			name := template[i+1 : i+end]
			value, ok := values[name]
			if !ok {
				return "", &missingError{name: name}
			}
			out.WriteString(value)
			i += end
		default:
			out.WriteByte(c)
		}
	}
	return out.String(), nil
}

func (w *whisper) transcribe(ctx context.Context, job *speech.Job, path string, hints speech.Hints) speech.Transcript {
	r := speech.Recognizer{Name: config.Name}
	if hints.Prompt != "" {
		speech.PromptIgnored("STT provider 'local_command'")
	}
	c := w.command(job)
	if c.none() {
		return r.Failure(absent)
	}
	language := strs.Filled(speech.LanguageCode(hints.Language, nil), "en")
	text, failure, err := w.run(ctx, job, path, c, language, hints.Model)
	switch {
	case err == nil && failure != "":
		return r.Failure(failure)
	case err == nil:
		log.Info().
			Msgf("Transcribed %s via local STT command (%s, %d chars)", filepath.Base(path), hints.Model, utf8.RuneCountInString(text))
		return r.Heard(text)
	}
	if missing, ok := errors.AsType[*missingError](err); ok {
		return r.Failure(fmt.Sprintf("Invalid %s template, missing placeholder: %s", speechconfig.LocalCommandEnv, missing.name))
	}
	if exited, ok := errors.AsType[*exitedError](err); ok {
		log.Error().Msgf("Local STT command failed for %s: %s", path, exited.detail)
		return r.Failure("Local STT failed: " + exited.detail)
	}
	if speech.IsConfig(err) {
		return r.Failure(err.Error())
	}
	log.Error().Msgf("Unexpected error during local command transcription: %v", err)
	return r.Failure(fmt.Sprintf("Local transcription failed: %v", err))
}

// run returns the text in the program's first .txt file, or the failure reason when the program did not write a .txt file.
func (w *whisper) run(ctx context.Context, job *speech.Job, path string, c command, language, model string) (string, string, error) {
	template, err := w.template(ctx, job, c, language, model)
	if err != nil {
		return "", "", err
	}
	output, err := os.MkdirTemp(job.Scratch(), "icebath-local-stt-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(output)
	audio := path
	if !native[strings.ToLower(filepath.Ext(path))] {
		ffmpeg := job.FFmpeg(ctx)
		if ffmpeg == "" {
			return "", "Local STT fallback requires ffmpeg for non-WAV inputs, but ffmpeg was not found", nil
		}
		audio = filepath.Join(output, strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))+".wav")
		if captured, err := speech.Run(ctx, []string{ffmpeg, "-y", "-i", path, audio}, deadline, job.Environ(nil)); err != nil {
			if strings.Contains(err.Error(), "timed out") {
				log.Error().Msg("ffmpeg conversion timed out for " + path)
				return "", "Audio conversion for local STT timed out", nil
			}
			detail := speech.Detail(captured, err)
			log.Error().Msgf("ffmpeg conversion failed for %s: %s", path, detail)
			return "", "Failed to convert audio for local STT: " + detail, nil
		}
	}
	line, err := format(template, map[string]string{"input_path": strs.Quote(audio), "output_dir": strs.Quote(output),
		"language": strs.Quote(language), "model": strs.Quote(model)})
	if err != nil {
		return "", "", err
	}
	argv, err := strs.Shell(line)
	if err != nil {
		return "", "", err
	}
	if captured, err := speech.Run(ctx, argv, deadline, job.Environ(nil)); err != nil {
		if _, ok := errors.AsType[*terminal.ExitError](err); ok {
			return "", "", &exitedError{detail: speech.Detail(captured, err)}
		}
		return "", "", err
	}
	texts, _ := filepath.Glob(filepath.Join(output, "*.txt"))
	slices.Sort(texts)
	if len(texts) == 0 {
		return "", "Local STT command completed but did not produce a .txt transcript", nil
	}
	data, err := os.ReadFile(texts[0])
	if err != nil {
		return "", "", err
	}
	return speech.Decoded(data), "", nil
}
