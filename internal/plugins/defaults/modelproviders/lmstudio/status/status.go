package status

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	lmstudioconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	providers   *provider.Registry
	credentials *credentials.Registry
	loader      *loader.Loader
}

// Register registers the LM Studio status section.
func Register(registry *status.Registry, providers *provider.Registry, creds *credentials.Registry, l *loader.Loader) {
	registry.Register(report{providers: providers, credentials: creds, loader: l})
}

// Sections reports configured LM Studio providers, models loaded by this process, and live server state.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	cfg := ask.Config
	var instances []provider.Instance
	for _, instance := range r.providers.Instances(cfg) {
		if instance.Spec.Name == lmstudioconfig.Name {
			instances = append(instances, instance)
		}
	}
	if len(instances) == 0 {
		return nil
	}
	row := status.Row{Label: lmstudioconfig.Title}
	if len(instances) == 1 {
		row.Value = status.Chosen(cfg, instances[0].Settings.Key(lmstudioconfig.Load))
	} else {
		row.Value = strs.Count(len(instances), "provider")
		for _, instance := range instances {
			row.Rows = append(row.Rows, status.Row{Label: instance.Label(), Value: status.Chosen(cfg, instance.Settings.Key(lmstudioconfig.Load))})
		}
	}
	for _, held := range r.loader.Held() {
		value := "Loaded " + strs.Rounded(time.Since(held.Loaded)) + " ago, used " + strs.Rounded(time.Since(held.Used)) + " ago"
		if held.Context > 0 {
			value = strs.Thousands(held.Context) + " tokens, " + value
		}
		if held.Idle > 0 {
			value += ", unloaded after " + strs.Span(held.Idle) + " idle"
		}
		row.Rows = append(row.Rows, status.Row{Label: held.Model, Value: value, Notes: []string{"Loaded by icebath on " + held.Server + "."}})
	}
	if ask.Depth == status.Deep {
		for _, instance := range instances {
			row.Rows = append(row.Rows, r.holding(ctx, cfg, instance))
		}
	}
	return []status.Section{{Name: status.Models, Rows: []status.Row{row}}}
}

// holding queries the provider server for currently loaded models within a 10s timeout.
func (r report) holding(ctx context.Context, cfg *config.Config, instance provider.Instance) status.Row {
	row := status.Row{Label: instance.Label() + " models"}
	route, err := r.credentials.Route(ctx, instance, "", nil)
	if err != nil {
		row.Value, row.Mark, row.Notes = "Unavailable", status.Bad, []string{strs.Full(err.Error())}
		return row
	}
	asking, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	holding, err := loader.Holding(asking, cfg, route)
	if err != nil {
		row.Value, row.Mark = "Unreachable at "+route.Shown(), status.Bad
		row.Notes = []string{"Start LM Studio's server (Developer, then Start server), or correct the address in /providers."}
		return row
	}
	if len(holding) == 0 {
		row.Value, row.Mark = "No model loaded", status.Off
		return row
	}
	row.Value, row.Mark = strs.Count(len(holding), "model")+" loaded", status.Good
	for _, model := range slices.Sorted(maps.Keys(holding)) {
		value := "Loaded"
		if n := holding[model]; n > 0 {
			value = fmt.Sprintf("Loaded, %s tokens", strs.Thousands(n))
		}
		row.Rows = append(row.Rows, status.Row{Label: model, Value: value})
	}
	return row
}
