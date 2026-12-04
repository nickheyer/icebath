package status

import (
	"context"
	"fmt"

	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	trajectories *trajectories.Trajectories
}

func Register(host *status.Status, tj *trajectories.Trajectories) {
	host.Register(report{trajectories: tj})
}

// The trajectories of the profile: whether sessions are saved, the files kept and their size at every depth. Each file and the
// compressions going on in the full one
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	files := r.trajectories.Kept(cfg)
	saving := trajectories.Saving(cfg)
	if len(files) == 0 && !saving {
		if ask.Depth == status.Brief {
			return nil
		}
		return []status.Section{{Name: status.Sessions, Rows: []status.Row{{Label: "Trajectories", Value: "Not saved", Mark: status.Off}}}}
	}
	row := status.Row{Label: "Trajectories", Value: "Not saved", Mark: status.Off}
	if saving {
		row.Value, row.Mark = "Saved as each reply ends", status.Good
	}
	row.Value += fmt.Sprintf(", %s, %s", strs.Count(len(files), "file"), strs.Size(float64(r.trajectories.Size(cfg))))
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Sessions, Rows: []status.Row{row}}}
	}
	row.Rows = append(row.Rows, status.Row{Label: "Folder", Value: trajectories.Folder(cfg)})
	for _, file := range files {
		listed, ok := trajectories.List(file)
		if !ok {
			continue
		}
		row.Rows = append(row.Rows, status.Row{Label: listed.Title, Value: fmt.Sprintf("%s, %s", strs.Count(int(listed.Lines), "trajectory"),
			strs.Size(float64(listed.Size)))})
	}
	for _, job := range r.trajectories.Jobs(cfg) {
		if job.State != trajectories.Running && job.State != trajectories.Cut {
			continue
		}
		item := status.Row{Label: "Compression " + job.ID, Value: fmt.Sprintf("%s, %d of %d done", job.State, job.Done, job.Total)}
		if job.State == trajectories.Cut {
			item.Mark = status.Warn
		}
		row.Rows = append(row.Rows, item)
	}
	return []status.Section{{Name: status.Sessions, Rows: []status.Row{row}}}
}
