package doctor

import (
	"context"
	"os"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	batchconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/batch/server"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	batches   *server.Batches
	providers *provider.Registry
}

func Register(registry *doctor.Registry, batches *server.Batches, providers *provider.Registry) {
	registry.Register(checks{batches: batches, providers: providers})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "batch.folder", Title: "Batches", Area: doctor.AreaAutomation, Order: 60, Run: c.folder},
		{Name: "batch.cut", Title: "Batches cut short", Area: doctor.AreaAutomation, Order: 61, Run: c.cut},
		{Name: "batch.speed", Title: "Speed of batches", Area: doctor.AreaAutomation, Order: 62, Run: c.speed},
	}
}

// Whether Speed of the batch settings asks for a tier the profile's model, which a batch that names none runs on, does not have on its
// provider, so the rows go at normal speed
func (c checks) speed(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	speed := cfg.GetString(batchconfig.Speed)
	if model, where, untiered := c.providers.Untiered(cfg, "", "", speed); untiered {
		return []doctor.Finding{{Status: doctor.Note, Text: "Speed of batches is " + speed + ", which " + model + " does not have on " + where,
			Detail: "the rows of a batch that names no other model go at normal speed", Key: "untiered",
			Fix: "Set Speed of the batch settings to Normal, or start a batch on a model that has it."}}, nil
	}
	return nil, nil
}

// Whether the folder the batches of the profile keep their files in takes writes, once the profile has batches or names a folder of its
// own
func (c checks) folder(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	dir := server.Folder(cfg)
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return nil, nil
	}
	probe, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The folder of the batches takes no writes", Detail: doctor.Said(err),
			Fix: "Make " + dir + " writable by the user icebath runs as, free some disk space, or choose another Folder in the settings of " +
				"Batches.", Key: "unwritable"}}, nil
	}
	probe.Close()
	os.Remove(probe.Name())
	return []doctor.Finding{{Status: doctor.Good, Text: "The folder of the batches takes writes", Detail: filepath.Clean(dir)}}, nil
}

// Batches that were going on when the icebath that ran them ended, and batches that failed, each of which goes on from where it was
func (c checks) cut(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, record := range c.batches.Records(cfg) {
		name := record.Name
		switch record.State {
		case server.Cut:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The batch " + name + " was cut short",
				Detail: strs.Count(record.Done+record.Skipped, "row") + " of " + strs.Count(record.Total, "row") + " done",
				Fix:    "Continue it on the Batches screen, or with /batch continue " + name + ".", Key: "cut:" + name,
				Repair: func(context.Context) (string, error) {
					if _, err := c.batches.Continue(cfg, name); err != nil {
						return "", err
					}
					return "The batch " + name + " goes on where it was.", nil
				}})
		case server.Failed:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The batch " + name + " failed", Detail: strs.Full(record.Reason),
				Fix: "Put right what the batch says, then continue it on the Batches screen, or with /batch continue " + name + ".",
				Key: "failed:" + name})
		}
	}
	return out, nil
}
