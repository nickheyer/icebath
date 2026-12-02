package uninstall

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type left struct{}

func Register(host *uninstall.Uninstall) {
	host.Register(left{})
}

// The folders of other agent programs a profile put aside at the person's ask, which an uninstall never removes: they are the programs'
// own, and renaming one back gives it to its program again
func (left) Leftovers(_ context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	var out []uninstall.Leftover
	seen := map[string]bool{}
	for _, name := range names {
		record, err := migrate.Read(cfg.In(name))
		if err != nil {
			continue
		}
		for _, aside := range record.Cleaned {
			if seen[aside.To] || !fsx.Exists(aside.To) {
				continue
			}
			seen[aside.To] = true
			out = append(out, uninstall.Leftover{Title: "Folder of " + aside.Title + " put aside", Where: fsx.Tilde(aside.To),
				Part: uninstall.Data, Profile: name,
				Kept: "It is the program's own folder, renamed at your ask; it stays. Rename it back to " + fsx.Tilde(aside.From) +
					" to use the program again."})
		}
		for _, imp := range record.Imports {
			if imp.State == migrate.Undone {
				continue
			}
			for _, held := range imp.Things {
				if held.Kind != (migrate.Instructions{}).Kind() || held.Landed == nil || seen[held.Landed.Name] || !fsx.Exists(held.Landed.Name) {
					continue
				}
				seen[held.Landed.Name] = true
				out = append(out, uninstall.Leftover{Title: "Instruction file an import wrote", Where: fsx.Tilde(held.Landed.Name),
					Part: uninstall.Data, Profile: name, Kept: "It is an instruction file of your project now, which the agent of any program " +
						"may read; it stays."})
			}
		}
	}
	return out
}
