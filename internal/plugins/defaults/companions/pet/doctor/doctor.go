package doctor

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// asks maps each forced Rendering option to its protocol identifiers in the terminal capability report, built on first use.
var asks = sync.OnceValue(func() map[string][]string {
	return map[string][]string{
		pictures.Kitty: {pictures.ProtocolKittyCells, pictures.ProtocolKittyPlaced},
		pictures.ITerm: {pictures.ProtocolITerm},
		pictures.Sixel: {pictures.ProtocolSixel},
	}
})

type checks struct {
	pets    *store.Store
	hatches *hatchery.Hatchery
}

func Register(registry *doctor.Registry, pets *store.Store, hatches *hatchery.Hatchery) {
	registry.Register(checks{pets: pets, hatches: hatches})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "pet.files", Title: "Pets", Area: doctor.AreaStorage, Order: 80, Run: c.files},
		{Name: "pet.hatches", Title: "Hatches", Area: doctor.AreaStorage, Order: 81, Run: c.hatching},
		{Name: "pet.drawing", Title: "Pet rendering", Area: doctor.AreaSettings, Order: 80, Run: c.drawing},
	}
}

// hatching reports incomplete hatches (stopped, failed with saved images, or ready to save).
func (c checks) hatching(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var findings []doctor.Finding
	for _, it := range c.hatches.List(cfg.Profile()) {
		key := "hatch/" + it.ID
		switch it.State {
		case hatchery.Stopped:
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Hatch stopped when icebath closed", Detail: it.Title,
				Key: key, Fix: "Continue or discard it in /hatch."})
		case hatchery.Failed:
			findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "Hatch failed", Detail: it.Title + ": " + it.Error, Key: key,
				Fix: "Continue or discard it in /hatch."})
		case hatchery.Ready:
			findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "Hatched pet waiting to be kept", Detail: it.Title, Key: key,
				Fix: "Keep or discard it in /hatch."})
		}
	}
	return findings, nil
}

// files verifies installed pet sheets, checks the selected pet, and flags missing downloaded pets.
func (c checks) files(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if err := c.pets.Readable(); err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Pets directory is unreadable", Detail: doctor.Said(err),
			Fix: "Make " + c.pets.Dir() + " readable by the user running icebath.", Key: "folder"}}, nil
	}
	pets, broken, err := c.pets.List()
	if err != nil {
		return nil, err
	}
	var findings []doctor.Finding
	for _, b := range broken {
		findings = append(findings, c.broken(cfg, b.Name, b.Dir, b.Why))
	}
	for _, p := range pets {
		if ctx.Err() != nil {
			return findings, ctx.Err()
		}
		data, err := os.ReadFile(p.Sheet)
		if err == nil {
			var sheet *pet.Sheet
			if sheet, err = pet.Decode(data); err == nil {
				err = sheet.Check()
			}
		}
		if err != nil {
			findings = append(findings, c.broken(cfg, p.Name, p.Dir, strs.Full(err.Error())))
		}
	}
	if missing := c.pets.Missing(); len(missing) > 0 {
		names := make([]string, 0, len(missing))
		for name := range missing {
			names = append(names, name)
		}
		slices.Sort(names)
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Downloaded pets are missing from disk",
			Detail: strings.Join(names, ", "), Fix: "Repair redownloads them from their sources.", Key: "missing",
			Repair: func(ctx context.Context) (string, error) { return c.refetch(ctx, cfg, names) }})
	}
	if name := strings.TrimSpace(cfg.GetString(petconfig.Chosen)); name != "" {
		if _, err := c.pets.Find(name); err != nil {
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Selected pet is not installed", Detail: name,
				Fix: "Select another pet in /pets, or reinstall " + name + ".", Key: "chosen"})
		}
	}
	if len(findings) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "Installed pets are valid", Detail: strs.Count(len(pets), "pet")}}, nil
	}
	return findings, nil
}

// broken builds a finding for an invalid pet, offering auto-repair for downloaded pets.
func (c checks) broken(cfg *config.Config, name, dir, why string) doctor.Finding {
	finding := doctor.Finding{Status: doctor.Warn, Text: "Pet " + name + " failed validation", Detail: why, Key: "broken/" + name,
		Fix: "Remove it in /pets, or restore the files in " + dir + "."}
	if _, downloaded := c.pets.Source(name); downloaded {
		finding.Fix = "Repair redownloads it."
		finding.Repair = func(ctx context.Context) (string, error) { return c.refetch(ctx, cfg, []string{name}) }
	}
	return finding
}

// refetch redownloads the named pets and returns a summary.
func (c checks) refetch(ctx context.Context, cfg *config.Config, names []string) (string, error) {
	var failed []string
	for _, name := range names {
		if _, err := c.pets.Refetch(ctx, cfg, name); err != nil {
			failed = append(failed, name+": "+doctor.Said(err))
		}
	}
	if len(failed) > 0 {
		return "", fmt.Errorf("Failed to redownload some pets. %s", strings.Join(failed, " "))
	}
	return "Redownloaded " + strs.Count(len(names), "pet") + ".", nil
}

// drawing checks whether the last terminal that displayed the pet supports the configured Rendering option.
func (c checks) drawing(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(petconfig.Enabled) {
		return nil, nil
	}
	asked := strings.ToLower(strings.TrimSpace(cfg.GetString(petconfig.Drawing)))
	ways, forced := asks()[asked]
	drawing, seen := c.pets.Drawn(cfg.Profile())
	if !forced || !seen {
		return nil, nil
	}
	if slices.ContainsFunc(drawing.Draws, func(way string) bool { return slices.Contains(ways, way) }) {
		return []doctor.Finding{{Status: doctor.Good, Text: "Last terminal supports configured pet rendering", Detail: asked}}, nil
	}
	terminal := drawing.Terminal
	if terminal == "" {
		terminal = "an unknown terminal"
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Last terminal does not support " + asked,
		Detail: terminal + "; rendered with text blocks", Key: "unsupported",
		Fix: "Set Rendering to Automatic in /settings under Pet, or use a terminal that supports " + asked + ".",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Change(petconfig.Drawing, pictures.Auto); err != nil {
				return "", err
			}
			return "Set Rendering to Automatic.", nil
		}}}, nil
}
