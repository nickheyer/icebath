package status

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/engine"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	engine *engine.Engine
}

func Register(registry *status.Registry, e *engine.Engine) {
	registry.Register(report{engine: e})
}

// Sections reports local server, engine, model, and GPU status sections.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	o := r.engine.Overview(ctx, cfg)
	_, own := r.engine.Own(cfg)
	if len(o.Models) == 0 && len(o.Installed) == 0 && !o.Running && !o.Enabled && !own {
		return nil
	}
	server := status.Row{Label: llamacppconfig.Title}
	switch {
	case o.Running:
		server.Value, server.Mark = fmt.Sprintf("Running on port %d, %s in memory", o.Server.Port, strs.Count(len(o.Loaded), "model")),
			status.Good
	case o.Enabled:
		server.Value, server.Mark = "Starts automatically when a local model is used", status.Off
	default:
		server.Value, server.Mark = "Stopped", status.Off
	}
	if o.Unready != "" {
		server.Mark, server.Notes = status.Warn, []string{o.Unready}
	}
	for _, l := range o.Loaded {
		row := status.Row{Label: l.ID, Value: fmt.Sprintf("%s, %dK context window", engine.Size(l.Memory), max(l.Granted, l.Window)/1024)}
		if l.Status == "loading" {
			row.Value = strings.TrimSuffix(l.Progress.Line(l.ID), ".")
		}
		server.Rows = append(server.Rows, row)
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Models, Rows: []status.Row{server}}}
	}
	rows := []status.Row{server}
	engineRow := status.Row{Label: "llama.cpp engine", Value: "None installed", Mark: status.Warn,
		Notes: []string{"Run /llamacpp install to install a compatible engine."}}
	if o.Picked {
		engineRow = status.Row{Label: "llama.cpp engine", Value: fmt.Sprintf("%s, build %s", o.Pick.Backend.Title, o.Pick.Version),
			Mark: status.Good}
	}
	if o.Running {
		restarts := 0
		for _, at := range r.engine.Deaths() {
			if time.Since(at) < 24*time.Hour {
				restarts++
			}
		}
		if restarts > 0 {
			engineRow.Notes = append(engineRow.Notes, fmt.Sprintf("Server restarted unexpectedly %s in the last 24 hours.", strs.Counted(float64(restarts),
				"time")))
		}
	}
	rows = append(rows, engineRow)
	models := status.Row{Label: "llama.cpp models", Value: fmt.Sprintf("%s, %s", strs.Count(len(o.Models), "model"), engine.Size(o.FolderSize))}
	for _, m := range o.Models {
		row := status.Row{Label: m.ID, Value: engine.Size(m.Size)}
		if m.Problem != "" {
			row.Mark, row.Notes = status.Bad, []string{m.Problem}
		}
		if m.ID == o.Primary {
			row.Value += ", default for new sessions"
		}
		models.Rows = append(models.Rows, row)
	}
	rows = append(rows, models, status.Row{Label: "Models folder", Value: fmt.Sprintf("%s, %s free", o.Folder, engine.Size(o.Free))})
	if len(o.GPUs) > 0 {
		g := o.GPUs[0]
		rows = append(rows, status.Row{Label: "GPU", Value: g.Title()})
	} else {
		rows = append(rows, status.Row{Label: "GPU", Value: "None (using CPU)", Mark: status.Off})
	}
	return []status.Section{{Name: status.Models, Rows: rows}}
}

// Logs returns the managed llama.cpp server log entry.
func (r report) Logs(*config.Config) []status.Log {
	return []status.Log{{Title: "Local model server", Path: r.engine.LogPath(), Held: true}}
}
