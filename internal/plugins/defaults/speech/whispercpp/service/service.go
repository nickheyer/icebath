// Package service implements local speech-to-text via stt.local_command, bundled whisper.cpp, or a whisper binary on PATH.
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
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/whispercpp/config"
	whisperpackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/whispercpp/packages"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// native reports whether ext is a format that a local program reads directly.
func native(ext string) bool {
	return ext == ".wav" || ext == ".aiff" || ext == ".aif"
}

// deadline is the timeout for a local transcription run.
const deadline = 300 * time.Second

// absent is the error message returned when no local whisper binary is configured or installed.
const absent = "No whisper binary found. Install whisper.cpp or whisper, or configure a command in Settings › Voice › " +
	"Speech to text › Command."

// exitedError reports a non-zero exit status from a local transcription command.
type exitedError struct{ detail string }

func (e *exitedError) Error() string { return e.detail }

func Register(registry *speech.Registry, host *packages.Packages) {
	w := &whisper{packages: host}
	registry.Register(speech.Services{Recognizing: []speech.Recognizer{{
		Name: config.Name, Title: "Local command", About: "Custom command or bundled whisper.cpp locally",
		Local: true, Rank: 2, Fallback: true, Label: "local command", Warning: "STT provider 'local_command' configured but unavailable",
		Missing: func(_ context.Context, job *speech.Job) string {
			if w.command(job).none() {
				return absent
			}
			return ""
		},
		Model:      func(job *speech.Job, model string) string { return strs.Filled(model, job.Text(config.Model, "")) },
		Language:   func(job *speech.Job) string { return job.Text(config.Language, "") },
		Transcribe: w.transcribe,
		Setup:      speech.Setup{Needs: "a whisper program"},
		Settings:   []string{speechconfig.LocalCommand, config.Model, config.VAD},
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

// bundled returns the path to the bundled whisper.cpp binary, or "" if not installed.
func (w *whisper) bundled() string {
	installed, err := w.packages.Installed(whisperpackages.WhisperCpp, false)
	if err != nil || installed == nil {
		return ""
	}
	return installed.Binary
}

// bundledArgs builds the argument vector for the bundled whisper.cpp binary without shell or template parsing.
func bundledArgs(binary, weights, vad, audio, output, language string) []string {
	return []string{
		binary,
		"-m", weights,
		"-f", audio,
		"-l", language,
		"-t", "4",
		"-bs", "5",
		"-bo", "5",
		"-ng",
		"-nt",
		"-otxt",
		"-of", filepath.Join(output, "transcript"),
		"--vad",
		"-vm", vad,
		"-vsd", "500",
	}
}

// programArgs builds the argument vector for a whisper binary found on PATH.
func programArgs(program, audio, output, language, model string) []string {
	argv := []string{program, audio}
	if model != "" {
		argv = append(argv, "--model", model)
	}
	return append(argv, "--output_format", "txt", "--output_dir", output, "--language", language)
}

// command identifies the local transcription runner: custom template, bundled binary, or PATH executable.
type command struct {
	own, bundled, program string
}

func (c command) none() bool { return c.own == "" && c.bundled == "" && c.program == "" }

// command selects the transcription runner for job.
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
	if invalid, ok := errors.AsType[*speech.ValueError](err); ok {
		return r.Failure(fmt.Sprintf("Invalid %s template: %s", speechconfig.LocalCommandEnv, invalid.Error()))
	}
	if timed, ok := errors.AsType[*speech.TimeoutError](err); ok {
		return r.Failure("Local STT failed: " + timed.Error())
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

// run executes the transcription command, converting non-WAV audio with ffmpeg first, and returns the generated transcript.
func (w *whisper) run(ctx context.Context, job *speech.Job, path string, c command, language, model string) (string, string, error) {
	var weightsFile, vad string
	if c.own == "" && c.bundled != "" {
		say := func(row speech.Row) {
			log.Info().Msgf("Downloading the whisper.cpp model file %s (%s)", row.ID, strs.Size(float64(row.Size)))
		}
		var err error
		if weightsFile, err = modelFile(ctx, job, model, language, say); err != nil {
			return "", "", err
		}
		if vad, err = detector(ctx, job, say); err != nil {
			return "", "", err
		}
	}
	output, err := os.MkdirTemp(job.Scratch(), "icebath-local-stt-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(output)
	audio := path
	if !native(strings.ToLower(filepath.Ext(path))) {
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
	if c.own != "" {
		values := map[string]string{"input_path": audio, "output_dir": output, "language": language, "model": model}
		if _, _, err := job.ShellTemplate(ctx, c.own, values, deadline, nil, "stt-command"); err != nil {
			if exited, ok := errors.AsType[*speech.ExitError](err); ok {
				return "", "", &exitedError{detail: exited.Detail()}
			}
			return "", "", err
		}
	} else {
		var argv []string
		if c.bundled != "" {
			argv = bundledArgs(c.bundled, weightsFile, vad, audio, output, language)
		} else {
			argv = programArgs(c.program, audio, output, language, model)
		}
		if captured, err := speech.Run(ctx, argv, deadline, job.Environ(nil)); err != nil {
			if _, ok := errors.AsType[*terminal.ExitError](err); ok {
				return "", "", &exitedError{detail: speech.Detail(captured, err)}
			}
			return "", "", err
		}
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
