// Package models lists keyword spotting model archives from the sherpa-onnx release.
package models

import (
	"context"
	"strings"
	"sync/atomic"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sherpaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/sherpa/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// Repository and Release identify the GitHub release hosting sherpa-onnx keyword models.
const (
	Repository = "k2-fsa/sherpa-onnx"
	Release    = "kws-models"
)

// archives lists supported compressed archive extensions.
var archives = []string{".tar.bz2", ".tbz2", ".tar.gz", ".tgz", ".tar.xz", ".txz", ".tar.zst", ".tzst", ".tar", ".zip"}

// Archive reports whether name ends with a supported archive extension.
func Archive(name string) bool {
	name = strings.ToLower(name)
	for _, suffix := range archives {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}

func list(env httpx.Env, read bool) speech.List {
	l := speech.List{Service: sherpaconfig.Name, Name: "keyword models", Source: []string{Repository, Release}}
	if read {
		l.Read = func(ctx context.Context) ([]speech.Row, error) {
			files, err := listing.ReleaseAssets(ctx, env, Repository, Release)
			if err != nil {
				return nil, err
			}
			var rows []speech.Row
			for _, file := range files {
				if !Archive(file.Name) || file.SHA256 == "" {
					continue
				}
				row := speech.FileRow(file)
				row.Kind = speech.KindWake
				rows = append(rows, row)
			}
			return rows, nil
		}
	}
	return l
}

// List returns a speech.List of keyword model archives with SHA-256 digests from the GitHub release.
func List(env httpx.Env) speech.List { return list(env, true) }

// Kept returns cached keyword model rows from disk without querying GitHub.
func Kept(sp *speech.Speech, values *config.Config) []speech.Row {
	job := sp.Local()
	if values != nil {
		job = sp.Job(values)
	}
	rows, _ := job.Rows(context.Background(), list(nil, false), false)
	return rows
}

// Names returns a config option provider backed by cached keyword models, triggering a background fetch if the cache is empty.
func Names(sp *speech.Speech) func(*config.Config) []config.Option {
	var fetching atomic.Bool
	return func(values *config.Config) []config.Option {
		job := sp.Job(values)
		rows := Kept(sp, values)
		if len(rows) == 0 {
			// One fetch at a time fills the cache that later option reads find, and the speech host ends and waits for it.
			if fetching.CompareAndSwap(false, true) && !sp.Go(func(ctx context.Context) {
				defer fetching.Store(false)
				if _, err := job.Rows(ctx, List(values.Getenv), false); err != nil {
					log.Debug().Err(err).Msg("Failed to fetch keyword model list")
				}
			}) {
				fetching.Store(false)
			}
			return nil
		}
		options := make([]config.Option, 0, len(rows))
		for _, row := range rows {
			options = append(options, config.Option{Value: row.ID, About: row.Describe()})
		}
		return options
	}
}
