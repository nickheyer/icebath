package service

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/languages"
	languagesconfig "github.com/nickheyer/icebath/v2/internal/languages/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/piper/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Where the speech engine project publishes Piper's voices, converted for the engine, as the archives of one release.
const (
	engineRepository = "k2-fsa/sherpa-onnx"
	voiceRelease     = "tts-models"
)

// The release's asset name for each of Piper's voices is voicePrefix, the voice's own name, then voiceSuffix. This naming convention is the
// only source for the voice names.
const (
	voicePrefix = "vits-piper-"
	voiceSuffix = ".tar.bz2"
)

// espeakAsset is the release's archive of the phonemizer data that every voice converted from Piper's own files needs.
const espeakAsset = "espeak-ng-data.tar.bz2"

// Where Piper publishes its own voices with a description of each, which states each voice's language.
const (
	piperRepository = "rhasspy/piper-voices"
	piperCatalog    = "voices.json"
)

// voices returns the listing of the release's assets: Piper's voices by their own names, each with its archive's size and digest and the
// language that Piper's own catalog states for it, and the phonemizer data's archive.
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

// catalogEntry is what Piper's own catalog states about one voice.
type catalogEntry struct {
	languages, styles []string
	about             string
}

// described reads Piper's own catalog, keyed by voice name. When the catalog can't be read or has another shape, it returns nothing, and the
// voices are listed without languages.
func described(ctx context.Context, env httpx.Env) map[string]catalogEntry {
	raw, err := listing.HubFile(ctx, env, piperRepository, "main", piperCatalog)
	if err != nil {
		log.Debug().Err(err).Msg("Piper's voice catalog could not be read, so its voices are listed without languages")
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

// asset returns a listed row's download: the release's archive, checked by its digest from GitHub.
func asset(row speech.Row) speech.Asset {
	a := row.Asset()
	if name, ok := row.Extra["asset"].(string); ok && name != "" {
		a.Name = name
	}
	return a
}

// language returns the language that a voice is picked for when none is set: the spoken language set for speech to text, otherwise the
// profile's language, otherwise this computer's language.
func language(job *speech.Job) string {
	return cmp.Or(job.Text(speechconfig.Language, ""), job.Text(languagesconfig.Use, ""), languages.Computer())
}

// fitting returns the voice fit for the job: a listed voice with the job's language as its stated language. With no language known, every
// listed voice fits. A voice without a language in Piper's catalog does not fit any language.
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
		return speech.Row{}, fmt.Errorf("The %s release of %s could not be read: %w", voiceRelease, engineRepository, err)
	}
	return speech.Row{}, fmt.Errorf("The %s release of %s does not list %s.", voiceRelease, engineRepository, id)
}
