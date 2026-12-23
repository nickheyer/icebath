package uninstall

import (
	"context"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(host *uninstall.Uninstall) {
	host.Register(left{})
}

// Leftovers reports the session exports clients uploaded for a restore, so users see them before confirming data removal.
func (left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	if cfg == nil {
		return nil
	}
	uploads := filepath.Join(cfg.Dir(), sessions.UploadsFolder)
	if !fsx.IsDir(uploads) {
		return nil
	}
	return []uninstall.Leftover{{Title: "Session uploads folder", Where: uploads, Part: uninstall.Data, Paths: []string{uploads}}}
}
