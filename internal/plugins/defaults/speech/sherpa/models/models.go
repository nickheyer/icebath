// Package models lists the keyword spotting models that the speech engine project publishes as the archives of its keyword model release.
package models

import (
	"context"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	sherpaconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/sherpa/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Repository and Release are where the speech engine project publishes its keyword spotting models.
const (
	Repository = "k2-fsa/sherpa-onnx"
	Release    = "kws-models"
)

// archives are the archive formats that the package manager unpacks, which a model's asset can use.
var archives = []string{".tar.bz2", ".tbz2", ".tar.gz", ".tgz", ".tar.xz", ".txz", ".tar.zst", ".tzst", ".tar", ".zip"}

// Archive reports whether an asset name is an archive the package manager unpacks.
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

// List returns the keyword model listing: every archive asset in the release with a digest from GitHub, in the release's order, each by its
// asset name with its size and digest.
func List(env httpx.Env) speech.List { return list(env, true) }

// Kept returns the keyword models as the listing was last read and kept on disk, without asking GitHub.
func Kept(job *speech.Job) []speech.Row {
	rows, _ := job.Rows(context.Background(), list(nil, false), false)
	return rows
}

// Names lists the keyword models for the Model setting: the listing kept on disk. While none is kept, the release is read in the
// background, so the next showing lists them.
func Names(values *config.Config) []config.Option {
	job := &speech.Job{Config: values}
	rows := Kept(job)
	if len(rows) == 0 {
		go func() {
			if _, err := job.Rows(context.Background(), List(values.Getenv), false); err != nil {
				log.Debug().Err(err).Msg("The keyword model list could not be read")
			}
		}()
		return nil
	}
	options := make([]config.Option, 0, len(rows))
	for _, row := range rows {
		options = append(options, config.Option{Value: row.ID, About: row.Describe()})
	}
	return options
}
