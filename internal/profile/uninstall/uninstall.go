package uninstall

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(host *uninstall.Uninstall) {
	host.Register(left{})
}

// Leftovers returns profile shell aliases (removed with program or profile data) and export directories (removed with all data).
func (left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	var (
		aliases map[string][]string
		err     error
	)
	if cfg != nil {
		aliases, err = profile.AllAliasesIn(cfg.Dir())
	} else {
		aliases, err = profile.AllAliases()
	}
	if err != nil {
		log.Warn().Err(err).Msg("Failed to list profile shell commands for uninstall")
		dir, _ := profile.AliasDir()
		out = append(out, uninstall.Leftover{Title: "Profile shell commands", Where: dir, Part: uninstall.Program,
			Kept: "Could not read the shell command directory."})
	}
	for _, name := range slices.Sorted(maps.Keys(aliases)) {
		for _, alias := range aliases[name] {
			path, err := profile.OurAlias(alias)
			if err != nil || path == "" {
				continue
			}
			out = append(out, uninstall.Leftover{Title: "Profile shell command", Where: path, Part: uninstall.Program | uninstall.Data,
				Profile: name, Paths: []string{path}})
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return out
	}
	for _, dir := range []string{filepath.Join(home, ".icebath-profile-exports"),
		filepath.Join(os.TempDir(), fmt.Sprintf("icebath-profile-exports-%d", os.Getuid()))} {
		if fsx.IsDir(dir) {
			out = append(out, uninstall.Leftover{Title: "Profile export folder", Where: dir, Part: uninstall.Data, Paths: []string{dir}})
		}
	}
	return out
}
