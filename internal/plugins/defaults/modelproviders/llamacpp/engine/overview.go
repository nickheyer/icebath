package engine

import (
	"cmp"
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	llamacpppackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/packages"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Held describes a model currently loaded or loading in the managed server.
type Held struct {
	ID, Status string
	// Planned window, server-granted window, and sizing reason.
	Window, Granted int
	Reason          string
	// Estimated memory bytes, whether weights spill to RAM, and GPU/total layer counts.
	Memory     int64
	Spilled    bool
	Layers, Of int
	// Loading progress while the model is loading.
	Progress Progress
	// Timestamp of the last request sent to this model.
	Used time.Time
}

// Overview aggregates hardware, engine, server, and model state for UI and CLI reporting.
type Overview struct {
	// Hardware inventory and available memory budget.
	GPUs       []proc.GPU
	Memory     proc.Memory
	Battery    proc.Battery
	HasBattery bool
	CPU        []string
	Budget     Budget
	// Selected backend, evaluation ladder, installed packages, and active pick.
	Choice    string
	Ladder    []llamacpppackages.Step
	Installed []Pick
	Pick      Pick
	Picked    bool
	// Running server state and loaded models.
	Server  Record
	Running bool
	Loaded  []Held
	// Local models directory, contents, and free disk space.
	Models     []Model
	Folder     string
	FolderSize int64
	Free       int64
	// Autostart setting, default local model ID, and background jobs.
	Enabled bool
	Primary string
	Jobs    []Job
	// Supervisor error message, or empty when healthy.
	Unready string
}

// Overview collects current local model and server status.
func (e *Engine) Overview(ctx context.Context, cfg *config.Config) Overview {
	o := Overview{GPUs: proc.ReadGPUs(), CPU: proc.CPUFeatures(), Budget: e.Budget(true), Choice: e.config.GetString(llamacppconfig.Backend),
		Ladder: e.Ladder(), Installed: e.Installed(), Models: e.Models(), Folder: e.ModelsDir(), FolderSize: e.FolderSize(),
		Enabled: e.Enabled(), Jobs: e.Jobs(), Unready: e.Unready()}
	o.Memory, _ = proc.ReadMemory()
	o.Battery, o.HasBattery = proc.ReadBattery()
	o.Pick, o.Picked = e.Pick()
	if free, _, ok := fsx.Disk(o.Folder); ok {
		o.Free = free
	}
	o.Primary = e.primary(cfg)
	o.Server, o.Running = e.Running()
	if !o.Running {
		return o
	}
	listed, err := e.Listed(ctx, o.Server)
	if err != nil {
		return o
	}
	decisions, loading, used := e.Decisions(), e.Loading(), e.Used()
	b := e.Budget(true)
	for _, m := range listed {
		if !resident[m.Status] && m.Status != "loading" {
			continue
		}
		l := Held{ID: m.ID, Status: m.Status, Progress: loading[m.ID], Used: used[m.ID]}
		if d, ok := decisions[m.ID]; ok {
			l.Window, l.Reason, l.Spilled, l.Layers, l.Of = d.Window, d.Reason, d.Spilled, d.Layers, d.Of
		}
		if resident[m.Status] {
			l.Granted = e.Granted(ctx, o.Server, m.ID)
			e.noteSpeed(m.ID, e.metric(ctx, o.Server, m.ID, "llamacpp:predicted_tokens_seconds"))
		}
		if model, ok := e.Model(m.ID); ok {
			l.Memory = e.Held(model, b, cmp.Or(l.Granted, l.Window))
		}
		o.Loaded = append(o.Loaded, l)
	}
	return o
}

// primary returns the default model ID if the profile's primary provider is icebath's managed llama.cpp server.
func (e *Engine) primary(cfg *config.Config) string {
	providerKey, modelKey, ok := e.providers.Primary()
	if !ok {
		return ""
	}
	instance, ok := e.providers.Instance(cfg, cfg.GetString(providerKey))
	if !ok || instance.Spec.Name != llamacppconfig.Name || !e.Managed(instance.Spec.BaseURL) && instance.Spec.BaseURL != "" {
		return ""
	}
	return cfg.GetString(modelKey)
}
