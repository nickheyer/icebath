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

// Leftovers returns the shell commands that open icebath on a profile, which are removed with the program and with their profile's data,
// and the export folders outside the settings folder, which are removed with every profile's data.
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	aliases, err := profile.Aliases()
	if err != nil {
		log.Warn().Err(err).Msg("The profile shell commands could not be listed for an uninstall")
		dir, _ := profile.AliasDir()
		out = append(out, uninstall.Leftover{Title: "Profile shell commands", Where: dir, Part: uninstall.Program,
			Kept: "The shell command folder could not be read."})
	}
	for _, name := range slices.Sorted(maps.Keys(aliases)) {
		path, err := profile.OurAlias(aliases[name])
		if err != nil || path == "" {
			continue
		}
		out = append(out, uninstall.Leftover{Title: "Profile shell command", Where: path, Part: uninstall.Program | uninstall.Data,
			Profile: name, Paths: []string{path}})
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
