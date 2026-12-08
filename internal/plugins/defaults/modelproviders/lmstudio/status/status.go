package status

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	lmstudioconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/lmstudio/loader"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	providers   *provider.Registry
	credentials *credentials.Registry
	loader      *loader.Loader
}

// What LM Studio holds for icebath
func Register(registry *status.Registry, providers *provider.Registry, creds *credentials.Registry, l *loader.Loader) {
	registry.Register(report{providers: providers, credentials: creds, loader: l})
}

// The LM Studio providers of the profile, in the full report how its models load and what icebath loaded in this process, in the deep one
// what each server holds now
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
		value := "Loaded " + strs.Rounded(time.Since(held.Loaded)) + " ago, asked " + strs.Rounded(time.Since(held.Used)) + " ago"
		if held.Context > 0 {
			value = strs.Thousands(held.Context) + " tokens, " + value
		}
		if held.Idle > 0 {
			value += ", unloaded after " + strs.Span(held.Idle) + " unasked"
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

// What the server of the provider holds now, asked within the report's deadline
func (r report) holding(ctx context.Context, cfg *config.Config, instance provider.Instance) status.Row {
	row := status.Row{Label: instance.Label() + " holds"}
	route, err := r.credentials.Route(ctx, instance, "", nil)
	if err != nil {
		row.Value, row.Mark, row.Notes = "Can't be asked", status.Bad, []string{strs.Full(err.Error())}
		return row
	}
	asking, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	holding, err := loader.Holding(asking, cfg, route)
	if err != nil {
		row.Value, row.Mark = "Does not answer at "+route.Shown(), status.Bad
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
