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

// A model the server holds or loads: how it stands, the window it was given, its memory and its layers on the graphics
type Held struct {
	ID, Status string
	// Window the presets give it, the one the server granted where it says, and why it is what it is
	Window, Granted int
	Reason          string
	// Bytes it holds, its weights spill to the computer's memory, and its layers on the graphics and in all
	Memory     int64
	Spilled    bool
	Layers, Of int
	// How far its load is while it loads
	Progress Progress
	// When a request last went to it
	Used time.Time
}

// Everything the screens, the report and the slash command say of the local models of this computer
type Overview struct {
	// The computer: its graphics, memory, battery and processor's instruction sets, and what it has for models
	GPUs       []proc.GPU
	Memory     proc.Memory
	Battery    proc.Battery
	HasBattery bool
	CPU        []string
	Budget     Budget
	// The engine: the choice of the settings, the ladder of backends with why, those installed, the one a start takes
	Choice    string
	Ladder    []llamacpppackages.Step
	Installed []Pick
	Pick      Pick
	Picked    bool
	// The server, its models and the presets they were given
	Server  Record
	Running bool
	Loaded  []Held
	// The models of the folder, the folder, what it holds and what its disk has free
	Models     []Model
	Folder     string
	FolderSize int64
	Free       int64
	// The server starts by itself, and the model of new sessions where it is a local one
	Enabled bool
	Primary string
	Jobs    []Job
	// Why the supervision is not well, empty when it is
	Unready string
}

// What the local models are on this computer now, read from it alone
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

// The model of new sessions of the profile when its provider is one of the local models of this server, empty otherwise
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
