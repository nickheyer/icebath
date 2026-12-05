package service

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/neutts/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
)

// publisher is the Hugging Face account where NeuTTS publishes its models.
const publisher = "neuphonic"

// codecDefault prints the codec repository that the installed NeuTTS loads when it is given none.
const codecDefault = `import inspect
from neutts import NeuTTS
codec = inspect.signature(NeuTTS.__init__).parameters.get("codec_repo")
print(codec.default if codec is not None and isinstance(codec.default, str) else "")
`

// models returns the NeuTTS speech model listing: the publisher's repositories made for speech generation, the most downloaded first, each
// with its files' total size. The codec that the installed NeuTTS loads is left out because it is not a speech model.
func models(job *speech.Job) speech.List {
	env := job.Config.Getenv
	installed := job.Provisioned(config.Extra)
	return speech.List{Service: config.Name, Name: "models", Source: []string{publisher, strconv.FormatBool(installed)},
		Read: func(ctx context.Context) ([]speech.Row, error) {
			repos, err := listing.HubRepos(ctx, env, url.Values{"author": {publisher}, "pipeline_tag": {"text-to-speech"}, "sort": {"downloads"},
				"direction": {"-1"}})
			if err != nil {
				return nil, err
			}
			codec := ""
			if installed {
				codec = packagedCodec(ctx, job)
			}
			var rows []speech.Row
			for _, repo := range repos {
				if repo.ID == codec {
					continue
				}
				row := speech.Row{}
				row.ID, row.Repo, row.Kind, row.Released = repo.ID, repo.ID, speech.KindSpeech, repo.Created
				if repo.Gated {
					row.Extra = map[string]any{"gated": true}
					row.About = "Hugging Face serves it only to signed in accounts that accepted its terms."
				}
				rows = append(rows, row)
			}
			if len(rows) == 0 {
				return nil, errors.New(publisher + " does not list any speech generation models")
			}
			var wait sync.WaitGroup
			slots := make(chan struct{}, 6)
			for i := range rows {
				wait.Add(1)
				go func(row *speech.Row) {
					defer wait.Done()
					slots <- struct{}{}
					defer func() { <-slots }()
					files, err := listing.HubFiles(ctx, env, row.Repo)
					if err != nil {
						log.Debug().Err(err).Str("repo", row.Repo).Msg("A NeuTTS model's files could not be listed")
						return
					}
					for _, file := range files {
						row.Size += file.Size
					}
				}(&rows[i])
			}
			wait.Wait()
			return rows, nil
		}}
}

// packagedCodec returns the codec repository that the installed NeuTTS loads by default, empty when it can't be read.
func packagedCodec(ctx context.Context, job *speech.Job) string {
	stdout, stderr, code, err := job.Helper(ctx, config.Extra, []string{"-c", codecDefault}, time.Minute)
	if err != nil || code != 0 {
		log.Debug().Err(err).Str("stderr", strings.TrimSpace(stderr)).Msg("NeuTTS's default codec could not be read")
		return ""
	}
	return strings.TrimSpace(stdout)
}

// fits reports whether a model can be loaded with the profile's environment: a model that Hugging Face serves only to signed in accounts
// needs HF_TOKEN.
func fits(job *speech.Job) func(speech.Row) bool {
	signedIn := job.Getenv("HF_TOKEN") != "" || job.Getenv("HUGGING_FACE_HUB_TOKEN") != ""
	return func(row speech.Row) bool { return signedIn || row.Extra["gated"] != true }
}

// model returns the model to load: the setting, otherwise the first listed model that fits.
func model(ctx context.Context, job *speech.Job) (string, error) {
	return job.Choose(ctx, config.Model, models(job), fits(job), "NeuTTS model")
}
