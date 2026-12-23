package service

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/languages"
	languagesconfig "github.com/lotekrelay/icebath/v2/internal/languages/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/piper/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// GitHub repository and release tag hosting converted Piper voice archives.
const (
	engineRepository = "k2-fsa/sherpa-onnx"
	voiceRelease     = "tts-models"
)

// Voice asset filenames follow the pattern <voicePrefix><name><voiceSuffix>.
const (
	voicePrefix = "vits-piper-"
	voiceSuffix = ".tar.bz2"
)

// espeakAsset is the release archive containing espeak-ng phonemizer data.
const espeakAsset = "espeak-ng-data.tar.bz2"

// Hugging Face repository and catalog file for Piper voice metadata.
const (
	piperRepository = "rhasspy/piper-voices"
	piperCatalog    = "voices.json"
)

// voices lists Piper voice archives and phonemizer data from the sherpa release, enriched with Piper catalog metadata.
func voices(env httpx.Env) speech.List {
	return speech.List{Service: config.Name, Name: "voices", Source: []string{engineRepository, voiceRelease, piperRepository},
		Read: func(ctx context.Context) ([]speech.Row, error) {
			files, err := listing.ReleaseAssets(ctx, env, engineRepository, voiceRelease)
			if err != nil {
				return nil, err
			}
			described := described(ctx, env)
			var rows []speech.Row
			for _, file := range files {
				if file.SHA256 == "" {
					continue
				}
				row := speech.FileRow(file)
				row.Extra = map[string]any{"asset": file.Name}
				switch {
				case file.Name == espeakAsset:
				case strings.HasPrefix(file.Name, voicePrefix) && strings.HasSuffix(file.Name, voiceSuffix):
					row.ID = strings.TrimSuffix(strings.TrimPrefix(file.Name, voicePrefix), voiceSuffix)
					row.Kind = speech.KindVoice
					if about, ok := described[row.ID]; ok {
						row.Languages, row.Styles, row.About = about.languages, about.styles, about.about
					}
				default:
					continue
				}
				rows = append(rows, row)
			}
			return rows, nil
		}}
}

// catalogEntry stores language, quality, and description metadata for a Piper voice.
type catalogEntry struct {
	languages, styles []string
	about             string
}

// described fetches Piper's voices.json catalog keyed by voice ID, returning nil on fetch or parse errors.
func described(ctx context.Context, env httpx.Env) map[string]catalogEntry {
	raw, err := listing.HubFile(ctx, env, piperRepository, "main", piperCatalog)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to read Piper voice catalog; listing voices without language metadata")
		return nil
	}
	var catalog map[string]struct {
		Key      string `json:"key"`
		Quality  string `json:"quality"`
		Speakers int    `json:"num_speakers"`
		Language struct {
			Code    string `json:"code"`
			Name    string `json:"name_english"`
			Country string `json:"country_english"`
		} `json:"language"`
	}
	if err := json.Unmarshal(raw, &catalog); err != nil {
		var reply any
		_ = json.Unmarshal(raw, &reply)
		listing.Unexpected("Hugging Face", piperRepository+"/"+piperCatalog, reply)
		return nil
	}
	out := make(map[string]catalogEntry, len(catalog))
	for key, entry := range catalog {
		about := catalogEntry{}
		if code := strings.TrimSpace(entry.Language.Code); code != "" {
			about.languages = []string{code}
		}
		if quality := strings.TrimSpace(entry.Quality); quality != "" {
			about.styles = []string{quality}
		}
		var parts []string
		if name := strings.TrimSpace(entry.Language.Name); name != "" {
			if country := strings.TrimSpace(entry.Language.Country); country != "" {
				name += " (" + country + ")"
			}
			parts = append(parts, name)
		}
		if entry.Speakers > 1 {
			parts = append(parts, strconv.Itoa(entry.Speakers)+" speakers")
		}
		about.about = strings.Join(parts, ", ")
		out[cmp.Or(strings.TrimSpace(entry.Key), key)] = about
	}
	return out
}

// asset builds the download descriptor for a listed voice row.
func asset(row speech.Row) speech.Asset {
	a := row.Asset()
	if name, ok := row.Extra["asset"].(string); ok && name != "" {
		a.Name = name
	}
	return a
}

// language determines the preferred voice language from speech, profile, or system settings.
func language(job *speech.Job) string {
	return cmp.Or(job.Text(speechconfig.Language, ""), job.Text(languagesconfig.Use, ""), languages.Computer())
}

// fitting returns a filter matching listed voices for the job's preferred language, or all voices when no language is configured.
func fitting(job *speech.Job) func(speech.Row) bool {
	want := language(job)
	return func(row speech.Row) bool {
		if row.Kind != speech.KindVoice {
			return false
		}
		return want == "" || len(row.Languages) > 0 && row.Speaks(want)
	}
}

// listed returns the listed row for a voice or for the phonemizer data.
func listed(ctx context.Context, job *speech.Job, id string) (speech.Row, error) {
	rows, err := job.Rows(ctx, voices(job.Config.Getenv), false)
	if row, ok := speech.Find(rows, id); ok {
		return row, nil
	}
	if err != nil {
		return speech.Row{}, fmt.Errorf("Failed to read release %s from %s: %w", voiceRelease, engineRepository, err)
	}
	return speech.Row{}, fmt.Errorf("Release %s in %s does not contain %s.", voiceRelease, engineRepository, id)
}
