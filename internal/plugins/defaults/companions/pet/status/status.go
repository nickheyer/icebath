package status

import (
	"cmp"
	"context"
	"strings"
	"sync"

	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	pets    *store.Store
	hatches *hatchery.Hatchery
}

func Register(registry *status.Registry, pets *store.Store, hatches *hatchery.Hatchery) {
	registry.Register(report{pets: pets, hatches: hatches})
}

// ways maps client rendering protocols to display labels, built on first use.
var ways = sync.OnceValue(func() map[string]string {
	return map[string]string{pictures.ProtocolKittyCells: "kitty graphics", pictures.ProtocolKittyPlaced: "kitty graphics placed by position",
		pictures.ProtocolITerm: "iTerm2 images", pictures.ProtocolSixel: "sixel", pictures.WayBlocks: "text blocks", pictures.WayOff: "nothing"}
})

// states maps hatchery states to display labels, built on first use.
var states = sync.OnceValue(func() map[string]string {
	return map[string]string{hatchery.Drawing: "drawing looks", hatchery.Picking: "waiting for a pick", hatchery.Hatching: "drawing moves",
		hatchery.Ready: "waiting to be kept", hatchery.Stopped: "stopped"}
})

// Sections reports active pet status and, in full mode, installed pets, directory paths, and active hatches.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	row := status.Row{Label: "Pet", Value: "Hidden", Mark: status.Off}
	chosen, installed := r.pets.Chosen(cfg)
	switch {
	case !installed:
		row.Value = "None installed"
	case cfg.GetBool(petconfig.Enabled):
		row.Value, row.Mark = chosen.Title, status.Good
		if drawing, ok := r.pets.Drawn(cfg.Profile()); ok && drawing.Name == chosen.Name {
			row.Value += ", drawn with " + cmp.Or(ways()[drawing.Drawn], drawing.Drawn)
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
		labels := states()
		for _, it := range r.hatches.List(cfg.Profile()) {
			if it.Ended() {
				continue
			}
			row := status.Row{Label: it.Title, Value: cmp.Or(labels[it.State], it.State) + ", " + strs.Count(it.Images, "image") + " drawn"}
			switch it.State {
			case hatchery.Stopped:
				row.Mark = status.Warn
			case hatchery.Drawing, hatchery.Hatching:
				row.Mark = status.Good
			}
			hatchRow.Rows = append(hatchRow.Rows, row)
		}
		// Omit the hatches row when no hatches are active.
		if len(hatchRow.Rows) > 0 {
			hatchRow.Value = strs.Number(float64(len(hatchRow.Rows))) + " running"
			rows = append(rows, hatchRow)
		}
	}
	return []status.Section{{Name: "pet", Title: "Pet", Order: 850, Rows: rows}}
}
