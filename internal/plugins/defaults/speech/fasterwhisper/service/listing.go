package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/fasterwhisper/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// table prints the installed faster-whisper's own list of the models it downloads by name, each with the Hugging Face repository it
// downloads that name from when the package states it.
const table = `import json
from faster_whisper import available_models
try:
    from faster_whisper.utils import _MODELS as repos
except ImportError:
    repos = {}
if not isinstance(repos, dict):
    repos = {}
print(json.dumps([{"name": str(n), "repo": repos.get(n)} for n in available_models()]))
`

// hubSearch finds Hugging Face model repositories for faster-whisper's runtime: repositories in its library made for speech recognition,
// the most downloaded first.
var hubSearch = url.Values{"library": {"ctranslate2"}, "pipeline_tag": {"automatic-speech-recognition"}, "sort": {"downloads"},
	"direction": {"-1"}, "limit": {"30"}}

// hubBase returns the environment's Hugging Face address: HF_ENDPOINT when it is set, otherwise huggingface.co.
func hubBase(env httpx.Env) string {
	if base := strings.TrimRight(strings.TrimSpace(env("HF_ENDPOINT")), "/"); base != "" {
		return base
	}
	return "https://huggingface.co"
}

func hubHeaders(env httpx.Env) map[string]string {
	headers := map[string]string{"Accept": "application/json"}
	if token := cmp.Or(strings.TrimSpace(env("HF_TOKEN")), strings.TrimSpace(env("HUGGING_FACE_HUB_TOKEN"))); token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	return headers
}

// models returns the listing of the models faster-whisper offers: first the installed package's own list in its order, then the Hugging
// Face repositories its runtime loads, each with the size of its files and the languages its model card states.
func models(job *speech.Job) speech.List {
	env := httpx.Env(job.Config.Getenv)
	installed := job.Provisioned(config.Extra)
	return speech.List{Service: config.Name, Name: "models", Source: []string{hubBase(env), strconv.FormatBool(installed)},
		Read: func(ctx context.Context) ([]speech.Row, error) {
			var rows []speech.Row
			seen := map[string]bool{}
			own, ownErr := packaged(ctx, job, installed)
			for _, row := range own {
				rows = append(rows, row)
				seen[row.ID], seen[row.Repo] = true, true
			}
			repos, hubErr := listing.HubRepos(ctx, env, hubSearch)
			for _, repo := range repos {
				if seen[repo.ID] {
					continue
				}
				row := speech.Row{}
				row.ID, row.Repo, row.Kind, row.Released = repo.ID, repo.ID, speech.KindTranscription, repo.Created
				rows = append(rows, row)
			}
			if len(rows) == 0 {
				return nil, cmp.Or(ownErr, hubErr, errors.New("neither faster-whisper nor Hugging Face lists a model"))
			}
			describe(ctx, env, rows)
			return rows, nil
		}}
}

// packaged returns the installed package's own list of models, none while the package is not installed.
func packaged(ctx context.Context, job *speech.Job, installed bool) ([]speech.Row, error) {
	if !installed {
		return nil, nil
	}
	stdout, stderr, code, err := job.Helper(ctx, config.Extra, []string{"-c", table}, time.Minute)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, errors.New("faster-whisper could not list its models: " + strings.TrimSpace(stderr))
	}
	var reply any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &reply); err != nil {
		return nil, listing.Unexpected("faster-whisper", "available_models", strings.TrimSpace(stdout))
	}
	items, ok := reply.([]any)
	if !ok {
		return nil, listing.Unexpected("faster-whisper", "available_models", reply)
	}
	var rows []speech.Row
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		name := listing.Text(item["name"])
		if name == "" {
			continue
		}
		row := speech.Row{}
		row.ID, row.Repo, row.Kind = name, listing.Text(item["repo"]), speech.KindTranscription
		rows = append(rows, row)
	}
	return rows, nil
}

// describe fills each row that names a Hugging Face repository with the size of the repository's files and the languages its model card
// states, a few repositories at a time. A repository that can't be read is listed without them.
func describe(ctx context.Context, env httpx.Env, rows []speech.Row) {
	var wait sync.WaitGroup
	slots := make(chan struct{}, 6)
	for i := range rows {
		if rows[i].Repo == "" {
			continue
		}
		wait.Add(1)
		go func(row *speech.Row) {
			defer wait.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			if files, err := listing.HubFiles(ctx, env, row.Repo); err == nil {
				for _, file := range files {
					row.Size += file.Size
				}
			} else {
				log.Debug().Err(err).Str("repo", row.Repo).Msg("A faster-whisper model's files could not be listed")
			}
			languages, err := card(ctx, env, row.Repo)
			if err != nil {
				log.Debug().Err(err).Str("repo", row.Repo).Msg("A faster-whisper model's card could not be read")
			}
			row.Languages = languages
		}(&rows[i])
	}
	wait.Wait()
}

// card returns the languages that a repository's model card states.
func card(ctx context.Context, env httpx.Env, repo string) ([]string, error) {
	address := hubBase(env) + "/api/models/" + repo
	reply, err := listing.Get(ctx, env, address, hubHeaders(env))
	if err != nil {
		return nil, err
	}
	object, ok := reply.(map[string]any)
	if !ok {
		return nil, listing.Unexpected("Hugging Face", address, reply)
	}
	data, _ := object["cardData"].(map[string]any)
	switch language := data["language"].(type) {
	case string:
		if language = strings.TrimSpace(language); language != "" {
			return []string{language}, nil
		}
	case []any:
		return listing.Texts(language), nil
	}
	return nil, nil
}

// fits returns the model fit for a transcription in the language. With a language, a model fits when it states that language or does not
// state any. With no language, a model fits when it states more than one language or does not state any, because only such a model can
// tell which language it hears. The languages are those that faster-whisper stated when it loaded the model, otherwise those its model card states.
func fits(job *speech.Job, language string) func(speech.Row) bool {
	return func(row speech.Row) bool {
		if learned := job.Learned(config.Name, row.ID); len(learned.Languages) > 0 {
			row.Languages = learned.Languages
		}
		if language != "" {
			return row.Speaks(language)
		}
		return len(row.Languages) != 1
	}
}
