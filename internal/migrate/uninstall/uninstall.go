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

// Leftovers returns the other agent programs' folders a profile renamed at the user's request, and the project instruction files an import
// wrote. An uninstall never removes them: each folder belongs to its program and works again when renamed back, and any agent program can
// read an instruction file.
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
			out = append(out, uninstall.Leftover{Title: "Renamed " + aside.Title + " folder", Where: aside.To, Part: uninstall.Data,
				Profile: name, Kept: "Its program owns it, so rename it back to " + aside.From + "."})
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
				out = append(out, uninstall.Leftover{Title: "Imported instruction file", Where: held.Landed.Name, Part: uninstall.Data,
					Profile: name, Kept: "Other agent programs may read this project file."})
			}
		}
	}
	return out
}
