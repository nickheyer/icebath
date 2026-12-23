package uninstall

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(host *uninstall.Uninstall) {
	host.Register(left{})
}

// Leftovers returns the profile launchers (removed with the program or the profile's data), the export folders (removed with all data)
// and the uploads folder of the settings folder (removed with all data).
func (left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	// Without a configuration there is no settings folder to look up launchers for.
	if cfg == nil {
		return out
	}
	aliases, err := profile.AllAliasesIn(cfg.Dir())
	if err != nil {
		log.Warn().Err(err).Msg("Failed to list profile launchers for uninstall")
		dir, _ := profile.AliasDir()
		out = append(out, uninstall.Leftover{Title: "Profile launchers", Where: dir, Part: uninstall.Program,
			Kept: "Could not read the launcher folder."})
	}
	for _, name := range slices.Sorted(maps.Keys(aliases)) {
		for _, alias := range aliases[name] {
			path, err := profile.OurAlias(alias)
			if err != nil || path == "" {
				continue
			}
			out = append(out, uninstall.Leftover{Title: "Profile launcher", Where: path, Part: uninstall.Program | uninstall.Data,
				Profile: name, Paths: []string{path}})
		}
	}
	if uploads := filepath.Join(cfg.Dir(), profile.UploadsFolder); fsx.IsDir(uploads) {
		out = append(out, uninstall.Leftover{Title: "Profile uploads folder", Where: uploads, Part: uninstall.Data, Paths: []string{uploads}})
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
