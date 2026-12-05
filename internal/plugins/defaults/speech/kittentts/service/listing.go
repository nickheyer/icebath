package service

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/kittentts/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// publisher is the Hugging Face account where KittenTTS publishes its models.
const publisher = "KittenML"

// modelConfig is the KittenTTS model repository file that lists the model's weights and voices.
const modelConfig = "config.json"

// models returns the KittenTTS model listing: the publisher's repositories with a config.json that lists voices, the most downloaded first,
// each with its voices in config.json order and its files' total size.
func models(env httpx.Env) speech.List {
	return speech.List{Service: config.Name, Name: "models", Source: []string{publisher},
		Read: func(ctx context.Context) ([]speech.Row, error) {
			repos, err := listing.HubRepos(ctx, env, url.Values{"author": {publisher}, "sort": {"downloads"}, "direction": {"-1"}})
			if err != nil {
				return nil, err
			}
			rows := make([]speech.Row, len(repos))
			var wait sync.WaitGroup
			slots := make(chan struct{}, 6)
			for i, repo := range repos {
				wait.Add(1)
				go func(row *speech.Row, repo listing.Repo) {
					defer wait.Done()
					slots <- struct{}{}
					defer func() { <-slots }()
					*row = describe(ctx, env, repo)
				}(&rows[i], repo)
			}
			wait.Wait()
			var listed []speech.Row
			for _, row := range rows {
				if len(row.Voices) > 0 {
					listed = append(listed, row)
				}
			}
			if len(listed) == 0 {
				return nil, errors.New(publisher + " does not have a repository with a config.json that lists voices")
			}
			return listed, nil
		}}
}

// describe returns a repository's row: the voices in its config.json and its files' total size. A repository with an unreadable config.json
// has no voices, so it is not listed.
func describe(ctx context.Context, env httpx.Env, repo listing.Repo) speech.Row {
	row := speech.Row{}
	row.ID, row.Repo, row.Kind, row.Released = repo.ID, repo.ID, speech.KindSpeech, repo.Created
	raw, err := listing.HubFile(ctx, env, repo.ID, "main", modelConfig)
	if err != nil {
		log.Debug().Err(err).Str("repo", repo.ID).Msg("A KittenTTS repository's config.json could not be read")
		return row
	}
	row.Voices = voicesOf(repo.ID, raw)
	if len(row.Voices) == 0 {
		return row
	}
	if files, err := listing.HubFiles(ctx, env, repo.ID); err == nil {
		for _, file := range files {
			row.Size += file.Size
		}
	}
	return row
}

// voicesOf returns the voices in a model's config.json: its voice_aliases keys in order, otherwise its voices field when that is a list. A
// config.json with another shape is logged, and the result is empty.
func voicesOf(repo string, raw []byte) []string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		listing.Unexpected("Hugging Face", repo+"/"+modelConfig, string(raw))
		return nil
	}
	if aliases, ok := fields["voice_aliases"]; ok {
		if keys := orderedKeys(aliases); len(keys) > 0 {
			return keys
		}
	}
	var names []string
	if err := json.Unmarshal(fields["voices"], &names); err == nil {
		return names
	}
	return nil
}

// orderedKeys returns a JSON object's keys in their written order. Anything that is not an object gives nil.
func orderedKeys(raw json.RawMessage) []string {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	var keys []string
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return keys
		}
		key, _ := token.(string)
		var skipped json.RawMessage
		if err := decoder.Decode(&skipped); err != nil {
			return keys
		}
		if key = strings.TrimSpace(key); key != "" {
			keys = append(keys, key)
		}
	}
	return keys
}

// model returns the model to load: the setting, otherwise the first listed model.
func model(ctx context.Context, job *speech.Job) (string, error) {
	return job.Choose(ctx, config.Model, models(job.Config.Getenv), func(row speech.Row) bool { return len(row.Voices) > 0 }, "KittenTTS model")
}

// voices returns a model's voices as rows: the voices that the model stated when it was loaded, otherwise the voices in its listing row.
func voices(ctx context.Context, job *speech.Job, name string) ([]speech.Row, error) {
	names := job.Facts(ctx, models(job.Config.Getenv), name).Voices
	rows := make([]speech.Row, 0, len(names))
	for _, voice := range names {
		row := speech.Row{}
		row.ID, row.Kind = voice, speech.KindVoice
		rows = append(rows, row)
	}
	return rows, nil
}

// voice returns the voice to speak with: the call's voice, otherwise the setting, otherwise the model's first voice.
func voice(ctx context.Context, job *speech.Job, request speech.Request, name string) (string, error) {
	if chosen := cmp.Or(strings.TrimSpace(request.Voice), job.Text(config.Voice, "")); chosen != "" {
		return chosen, nil
	}
	rows, _ := voices(ctx, job, name)
	if row, ok := speech.First(rows, nil); ok {
		return row.ID, nil
	}
	return "", speech.Misconfigured(fmt.Sprintf("No KittenTTS voice is set, and the model %s does not list any voices. Set Voice on the KittenTTS page.", name))
}
