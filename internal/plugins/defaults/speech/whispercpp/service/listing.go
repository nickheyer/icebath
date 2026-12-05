package service

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/whispercpp/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// The Hugging Face repositories whisper.cpp publishes its model files in: speech recognition models, and voice detection models.
const (
	weightsRepository = "ggerganov/whisper.cpp"
	vadRepository     = "ggml-org/whisper-vad"
)

// files returns the listing of a repository's model files: its .bin files that are stored with a sha256, in the repository's order, each
// with its size and digest.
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

// weights lists whisper.cpp's speech recognition model files.
func weights(job *speech.Job) speech.List {
	return files(job.Config.Getenv, weightsRepository, "models", speech.KindTranscription)
}

// detectors lists whisper.cpp's voice detection model files.
func detectors(job *speech.Job) speech.List {
	return files(job.Config.Getenv, vadRepository, "voice detection models", speech.KindFile)
}

// fitting returns the model file fit for a transcription in the language: a file with languages that are not known yet, or a file that
// speaks the language. A file's languages are known after it was downloaded and its header was read.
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

// whisper.cpp counts a model multilingual when its vocabulary has at least this many tokens, and transcribes only English with any other.
const multilingualVocabulary = 51865

// ggmlMagic starts every whisper.cpp model file's header.
const ggmlMagic = 0x67676d6c

// languages returns the languages a downloaded model file transcribes, by the rule whisper.cpp applies to its header: none stated for a
// multilingual model, English alone for any other.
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
		return nil, fmt.Errorf("%s is not a whisper.cpp model file.", file)
	}
	if header.Vocabulary >= multilingualVocabulary {
		return nil, nil
	}
	return []string{"en"}, nil
}

// modelFile returns the speech recognition model file's path, downloaded on first use: the name given when it is a file on this computer or
// a listed file. With no name, it is the first listed file that fits the language. When a downloaded file's header shows that it does not
// fit, the next file is tried.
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

// detector returns the voice detection model file's path, downloaded on first use: the setting's file on this computer or listed file,
// otherwise the first listed file.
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

// named returns a named model file's path: a file on this computer, otherwise the listed file, downloaded on first use.
func named(ctx context.Context, job *speech.Job, list speech.List, name, what string, say func(speech.Row)) (string, error) {
	if file := fsx.ExpandHome(name); fsx.IsFile(file) {
		return file, nil
	}
	rows, err := job.Rows(ctx, list, false)
	row, ok := speech.Find(rows, name)
	if !ok {
		if err != nil {
			return "", fmt.Errorf("The %s %s could not be found, because the list of them could not be read: %w", what, name, err)
		}
		return "", speech.Misconfigured(fmt.Sprintf("%s is not a file on this computer, and it is not a listed %s.", name, what))
	}
	return fetch(ctx, job, row, say)
}

// fetch downloads a listed file on first use, checked by the digest its listing states.
func fetch(ctx context.Context, job *speech.Job, row speech.Row, say func(speech.Row)) (string, error) {
	if !job.Speech.Fetched(row.Asset()) && say != nil {
		say(row)
	}
	return job.Speech.File(ctx, job.Config.Getenv, row.Asset())
}
