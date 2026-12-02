package uninstall

import (
	"context"
	"os"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct {
	cleanup *cleanup.Cleanup
}

func Register(registry *uninstall.Registry, c *cleanup.Cleanup) {
	registry.Register(left{cleanup: c})
}

// What disk cleanup tracks for each profile in the temporary folder of this computer, outside every profile's folder: throwaway files the
// agent made there, which go with that profile's data
func (l left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	temp := fsx.Resolved(os.TempDir())
	var out []uninstall.Leftover
	for _, name := range names {
		record, err := l.cleanup.Load(cfg.In(name))
		if err != nil {
			continue
		}
		for _, entry := range record.Entries {
			if entry.Root != temp || !fsx.Lexists(entry.Path) {
				continue
			}
			out = append(out, uninstall.Leftover{Title: "Temporary file the agent made", Where: entry.Path, Part: uninstall.Data, Profile: name,
				Paths: []string{entry.Path}})
		}
	}
	return out
}
