package uninstall

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(host *uninstall.Uninstall) {
	host.Register(left{})
}

// The shell commands that open icebath on a profile, which go with the program and with the data of their profile, and the folders outside
// the settings folder that exports of profiles were written to, which go with every profile's data
func (left) Leftovers(context.Context, *config.Config) []uninstall.Leftover {
	var out []uninstall.Leftover
	aliases, err := profile.Aliases()
	if err != nil {
		out = append(out, uninstall.Leftover{Title: "Shell commands of the profiles", Where: aliasDir(), Part: uninstall.Program,
			Kept: "The folder of the shell commands could not be read: " + err.Error() + "."})
	}
	for _, name := range slices.Sorted(maps.Keys(aliases)) {
		alias := aliases[name]
		path, err := profile.OurAlias(alias)
		if err != nil || path == "" {
			continue
		}
		out = append(out, uninstall.Leftover{Title: "Shell command " + alias, Where: path, Part: uninstall.Program | uninstall.Data,
			Profile: name, Paths: []string{path}})
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return out
	}
	for _, dir := range []string{filepath.Join(home, ".icebath-profile-exports"),
		filepath.Join(os.TempDir(), fmt.Sprintf("icebath-profile-exports-%d", os.Getuid()))} {
		if fsx.IsDir(dir) {
			out = append(out, uninstall.Leftover{Title: "Exports of profiles", Where: dir, Part: uninstall.Data, Paths: []string{dir}})
		}
	}
	return out
}

// Folder of the shell commands, as a person reads it
func aliasDir() string {
	dir, err := profile.AliasDir()
	if err != nil {
		return "~/.local/bin"
	}
	return dir
}
