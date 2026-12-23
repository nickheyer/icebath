package service

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/whispercpp/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Hugging Face repositories hosting whisper.cpp speech and VAD models.
const (
	weightsRepository = "ggerganov/whisper.cpp"
	vadRepository     = "ggml-org/whisper-vad"
)

// files lists .bin model files with SHA-256 digests from a Hugging Face repository.
func files(env httpx.Env, repository, name, kind string) speech.List {
	return speech.List{Service: config.Name, Name: name, Source: []string{repository},
		Read: func(ctx context.Context) ([]speech.Row, error) {
			listed, err := listing.HubFiles(ctx, env, repository)
			if err != nil {
				return nil, err
			}
			var rows []speech.Row
			for _, file := range listed {
				if !strings.EqualFold(path.Ext(file.Name), ".bin") || file.SHA256 == "" {
					continue
				}
				row := speech.FileRow(file)
				row.Kind = kind
				rows = append(rows, row)
			}
			return rows, nil
		}}
}

// weights lists whisper.cpp transcription model files.
func weights(job *speech.Job) speech.List {
	return files(job.Config.Getenv, weightsRepository, "models", speech.KindTranscription)
}

// detectors lists whisper.cpp VAD model files.
func detectors(job *speech.Job) speech.List {
	return files(job.Config.Getenv, vadRepository, "voice detection models", speech.KindFile)
}

// fitting filters transcription models by learned language support, allowing uninspected files to be tried once.
func fitting(job *speech.Job, language string, tried map[string]bool) func(speech.Row) bool {
	return func(row speech.Row) bool {
		if tried[row.ID] {
			return false
		}
		if learned := job.Learned(config.Name, row.ID); len(learned.Languages) > 0 {
			row.Languages = learned.Languages
		}
		return row.Speaks(language)
	}
}

// multilingualVocabulary is the minimum GGML vocabulary size for multilingual whisper.cpp models.
const multilingualVocabulary = 51865

// ggmlMagic is the expected little-endian magic header in GGML model files.
const ggmlMagic = 0x67676d6c

// languages reads the GGML header to determine supported languages (nil for multilingual, ["en"] for English-only).
func languages(file string) ([]string, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var header struct{ Magic, Vocabulary uint32 }
	if err := binary.Read(f, binary.LittleEndian, &header); err != nil {
		return nil, fmt.Errorf("%s is not a whisper.cpp model file: %w", file, err)
	}
	if header.Magic != ggmlMagic {
		return nil, fmt.Errorf("%s is not a whisper.cpp model file", file)
	}
	if header.Vocabulary >= multilingualVocabulary {
		return nil, nil
	}
	return []string{"en"}, nil
}

// modelFile resolves and downloads a whisper.cpp model file, checking GGML headers to skip incompatible language models when
// auto-selecting.
func modelFile(ctx context.Context, job *speech.Job, name, language string, say func(speech.Row)) (string, error) {
	list := weights(job)
	if name != "" {
		return named(ctx, job, list, name, "whisper.cpp model", say)
	}
	tried := map[string]bool{}
	for {
		chosen, err := job.Choose(ctx, config.Model, list, fitting(job, language, tried), "whisper.cpp model")
		if err != nil {
			return "", err
		}
		rows, _ := job.Rows(ctx, list, false)
		row, _ := speech.Find(rows, chosen)
		file, err := fetch(ctx, job, row, say)
		if err != nil {
			return "", err
		}
		stated, err := languages(file)
		if err != nil {
			return "", err
		}
		job.Learn(config.Name, row.ID, func(learned *speech.Row) { learned.Languages = stated })
		if row.Languages = stated; row.Speaks(language) {
			return file, nil
		}
		tried[row.ID] = true
	}
}

// detector resolves and downloads the configured or default whisper.cpp VAD model file.
func detector(ctx context.Context, job *speech.Job, say func(speech.Row)) (string, error) {
	list := detectors(job)
	if name := job.Text(config.VAD, ""); name != "" {
		return named(ctx, job, list, name, "whisper.cpp voice detection model", say)
	}
	chosen, err := job.Choose(ctx, config.VAD, list, nil, "whisper.cpp voice detection model")
	if err != nil {
		return "", err
	}
	rows, _ := job.Rows(ctx, list, false)
	row, _ := speech.Find(rows, chosen)
	return fetch(ctx, job, row, say)
}

// named resolves a local file path or downloads a listed model file by name.
func named(ctx context.Context, job *speech.Job, list speech.List, name, what string, say func(speech.Row)) (string, error) {
	if file := fsx.ExpandHome(name); fsx.IsFile(file) {
		return file, nil
	}
	rows, err := job.Rows(ctx, list, false)
	row, ok := speech.Find(rows, name)
	if !ok {
		if err != nil {
			return "", fmt.Errorf("Failed to find %s %q because the model list could not be fetched: %w", what, name, err)
		}
		return "", speech.Misconfigured(fmt.Sprintf("%s is neither a local file nor a listed %s.", name, what))
	}
	return fetch(ctx, job, row, say)
}

// fetch downloads and verifies a listed model asset on first use.
func fetch(ctx context.Context, job *speech.Job, row speech.Row, say func(speech.Row)) (string, error) {
	if !job.Speech.Fetched(row.Asset()) && say != nil {
		say(row)
	}
	return job.Speech.File(ctx, job.Config.Getenv, row.Asset())
}
