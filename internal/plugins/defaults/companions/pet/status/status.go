package status

import (
	"cmp"
	"context"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	pets    *store.Store
	hatches *hatchery.Hatchery
}

func Register(registry *status.Registry, pets *store.Store, hatches *hatchery.Hatchery) {
	registry.Register(report{pets: pets, hatches: hatches})
}

// states maps hatchery states to display labels, built on first use.
var states = sync.OnceValue(func() map[string]string {
	return map[string]string{hatchery.Drawing: "drawing looks", hatchery.Picking: "waiting for a pick", hatchery.Hatching: "drawing moves",
		hatchery.Ready: "waiting to be kept", hatchery.Stopped: "stopped"}
})

// Sections reports the installed pets and, in full mode, the pets that cannot be loaded, the folder, the index and active hatches.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	var rows []status.Row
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
		if len(pets) == 0 {
			installedRow.Value, installedRow.Mark = "None", status.Off
		}
		if ask.Depth != status.Brief {
			for _, b := range broken {
				installedRow.Rows = append(installedRow.Rows, status.Row{Label: b.Name, Value: "Can't be loaded", Mark: status.Warn,
					Notes: []string{strs.Full(b.Why)}})
			}
		}
		rows = append(rows, installedRow)
	}
	if ask.Depth != status.Brief {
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
