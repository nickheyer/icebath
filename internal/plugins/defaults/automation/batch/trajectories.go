package batch

import (
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type files struct {
	batches *server.Batches
}

// registerTrajectories exposes combined and compressed batch trajectory files for each profile.
func registerTrajectories(registry *trajectories.Registry, batches *server.Batches) {
	registry.Register(files{batches: batches})
}

func (f files) Files(cfg *config.Config) []trajectories.File {
	var out []trajectories.File
	for _, record := range f.batches.Records(cfg) {
		if path := record.Trajectories; path != "" && fsx.IsFile(path) {
			out = append(out, trajectories.File{Path: path, Title: "Batch " + record.Name, Kind: trajectories.KindBatch,
				Name: "batches/" + record.Name + "/" + filepath.Base(path)})
		}
		if record.Compressed != "" && fsx.IsFile(record.Compressed) {
			out = append(out, trajectories.File{Path: record.Compressed, Title: "Batch " + record.Name + ", compressed",
				Kind: trajectories.KindCompressed, Name: "batches/" + record.Name + "/" + filepath.Base(record.Compressed)})
		}
	}
	return out
}
