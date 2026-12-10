// Package installed registers scheduled job blueprints declared in active extension manifests.
package installed

import (
	"cmp"
	"slices"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

type blueprints struct {
	host *extensions.Extensions
}

func registerJobs(registry *runner.Registry, kinds *extensions.Registry) {
	registry.Register(blueprints{host: kinds.Host()})
}

// Sources returns nil because blueprints do not start runs directly.
func (blueprints) Sources() []runner.Source { return nil }

// Blueprints returns scheduled job blueprints from active profile extensions, namespaced by extension name.
func (b blueprints) Blueprints(cfg *config.Config) []runner.Blueprint {
	var out []runner.Blueprint
	for _, e := range b.host.Active(cfg) {
		for _, job := range e.Manifest.Jobs {
			slots := make([]runner.Slot, len(job.Slots))
			for i, slot := range job.Slots {
				slots[i] = runner.Slot{Name: slot.Name, Kind: cmp.Or(slot.Kind, runner.SlotText), Label: cmp.Or(slot.Label, slot.Name),
					Default: slot.Default, Options: slices.Clone([]string(slot.Options)), Optional: slot.Optional, Help: slot.Help, Strict: slot.Strict}
			}
			out = append(out, runner.Blueprint{Key: e.Name + ":" + job.Name, Title: cmp.Or(job.Title, job.Name), Description: job.About,
				Category: cmp.Or(job.Category, "general"), Schedule: job.Schedule, Prompt: job.Prompt, Slots: slots, Deliver: job.Deliver,
				Skills: slices.Clone([]string(job.Skills)), Plugin: e.Title()})
		}
	}
	return out
}
