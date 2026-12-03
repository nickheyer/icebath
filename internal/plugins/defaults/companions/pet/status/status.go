package status

import (
	"cmp"
	"context"
	"strings"

	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	pets    *store.Store
	hatches *hatchery.Hatchery
}

func Register(registry *status.Registry, pets *store.Store, hatches *hatchery.Hatchery) {
	registry.Register(report{pets: pets, hatches: hatches})
}

// Ways a window draws the pet, in words
var ways = map[string]string{"kitty": "kitty graphics", "kitty placed": "kitty graphics placed by position", "iterm2": "iTerm2 images",
	"sixel": "sixel", petconfig.DrawText: "text blocks", petconfig.DrawOff: "nothing"}

// The pet the profile shows and how the last window drew it at every depth; the installed pets, where they are kept and the index in the
// full report
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	row := status.Row{Label: "Pet", Value: "Put away", Mark: status.Off}
	chosen, installed := r.pets.Chosen(cfg)
	switch {
	case !installed:
		row.Value = "None installed"
	case cfg.GetBool(petconfig.Enabled):
		row.Value, row.Mark = chosen.Title, status.Good
		if drawing, ok := r.pets.Drawn(cfg.Profile()); ok && drawing.Name == chosen.Name {
			row.Value += ", drawn with " + cmp.Or(ways[drawing.Drawn], drawing.Drawn)
			if drawing.Terminal != "" {
				row.Value += " in " + drawing.Terminal
			}
		}
	}
	rows := []status.Row{row}
	if ask.Depth != status.Brief {
		pets, broken, err := r.pets.List()
		if err != nil {
			rows = append(rows, status.Row{Label: "Installed pets", Value: "Can't be read", Mark: status.Bad, Notes: []string{err.Error()}})
		} else {
			hatched, downloaded := 0, 0
			for _, p := range pets {
				switch {
				case p.Hatched():
					hatched++
				case p.Downloaded:
					downloaded++
				}
			}
			value := strs.Count(len(pets), "pet")
			var parts []string
			if hatched > 0 {
				parts = append(parts, strs.Number(float64(hatched))+" hatched")
			}
			if downloaded > 0 {
				parts = append(parts, strs.Number(float64(downloaded))+" downloaded")
			}
			if len(parts) > 0 {
				value += ", " + strings.Join(parts, ", ")
			}
			installedRow := status.Row{Label: "Installed pets", Value: value}
			for _, b := range broken {
				installedRow.Rows = append(installedRow.Rows, status.Row{Label: b.Name, Value: "Can't be drawn", Mark: status.Warn, Notes: []string{strs.Full(b.Why)}})
			}
			rows = append(rows, installedRow)
		}
		rows = append(rows, status.Row{Label: "Folder", Value: r.pets.Dir()}, status.Row{Label: "Index", Value: store.IndexOf(cfg)})
		hatchRow := status.Row{Label: "Hatches"}
		for _, it := range r.hatches.List(cfg.Profile()) {
			if it.Ended() {
				continue
			}
			row := status.Row{Label: it.Title, Value: it.State + ", " + strs.Count(it.Images, "picture") + " drawn"}
			switch it.State {
			case hatchery.Stopped:
				row.Mark = status.Warn
			case hatchery.Drawing, hatchery.Hatching:
				row.Mark = status.Good
			}
			hatchRow.Rows = append(hatchRow.Rows, row)
		}
		// The row shows only while a hatch runs, since an empty value would be a stand-in.
		if len(hatchRow.Rows) > 0 {
			hatchRow.Value = strs.Number(float64(len(hatchRow.Rows))) + " under way"
			rows = append(rows, hatchRow)
		}
	}
	return []status.Section{{Name: "pet", Title: "Pet", Order: 850, Rows: rows}}
}
