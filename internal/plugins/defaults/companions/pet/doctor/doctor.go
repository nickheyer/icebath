package doctor

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// asks maps each forced Rendering method to its protocol names in a window's drawing report.
var asks = map[string][]string{
	pictures.Kitty: {pictures.ProtocolKittyCells, pictures.ProtocolKittyPlaced},
	pictures.ITerm: {pictures.ProtocolITerm},
	pictures.Sixel: {pictures.ProtocolSixel},
}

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

// hatching finds the profile's hatches left halfway: a hatch that stopped because icebath closed, a failed hatch that kept its paid
// pictures, and a hatched pet never kept. Continuing draws more pictures, which cost money, so only the user continues.
func (c checks) hatching(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var findings []doctor.Finding
	for _, it := range c.hatches.List(cfg.Profile()) {
		key := "hatch/" + it.ID
		switch it.State {
		case hatchery.Stopped:
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "A hatch stopped because icebath closed", Detail: it.Title,
				Key: key, Fix: "Continue or discard it in /hatch."})
		case hatchery.Failed:
			findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "A hatch failed", Detail: it.Title + ": " + it.Error, Key: key,
				Fix: "Continue or discard it in /hatch."})
		case hatchery.Ready:
			findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "A hatched pet is waiting to be kept", Detail: it.Title, Key: key,
				Fix: "Keep or discard it in /hatch."})
		}
	}
	return findings, nil
}

// files checks that every installed pet reads and draws, that the profile's chosen pet is installed, and that the downloaded pets a
// restore left out are back.
func (c checks) files(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if err := c.pets.Readable(); err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The pets folder can't be read", Detail: doctor.Said(err),
			Fix: "Make " + c.pets.Dir() + " readable by the user that runs icebath.", Key: "folder"}}, nil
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
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Downloaded pets are missing from their folder",
			Detail: strings.Join(names, ", "), Fix: "Repair downloads them again from their sources.", Key: "missing",
			Repair: func(ctx context.Context) (string, error) { return c.refetch(ctx, cfg, names) }})
	}
	if name := strings.TrimSpace(cfg.GetString(petconfig.Chosen)); name != "" {
		if _, err := c.pets.Find(name); err != nil {
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The profile's pet is not installed", Detail: name,
				Fix: "Pick another pet in /pets, or install " + name + " again.", Key: "chosen"})
		}
	}
	if len(findings) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "The installed pets can be drawn", Detail: strs.Count(len(pets), "pet")}}, nil
	}
	return findings, nil
}

// broken returns the finding for a pet that can't be drawn. A repair downloads a downloaded pet again, and only the user can mend one of
// their own.
func (c checks) broken(cfg *config.Config, name, dir, why string) doctor.Finding {
	finding := doctor.Finding{Status: doctor.Warn, Text: "The pet " + name + " can't be drawn", Detail: why, Key: "broken/" + name,
		Fix: "Remove it in /pets, or restore the files in " + dir + "."}
	if _, downloaded := c.pets.Source(name); downloaded {
		finding.Fix = "Repair downloads it again."
		finding.Repair = func(ctx context.Context) (string, error) { return c.refetch(ctx, cfg, []string{name}) }
	}
	return finding
}

// refetch downloads the named pets again and says how many came back.
func (c checks) refetch(ctx context.Context, cfg *config.Config, names []string) (string, error) {
	var failed []string
	for _, name := range names {
		if _, err := c.pets.Refetch(ctx, cfg, name); err != nil {
			failed = append(failed, name+": "+doctor.Said(err))
		}
	}
	if len(failed) > 0 {
		return "", fmt.Errorf("Some pets could not be downloaded again. %s", strings.Join(failed, " "))
	}
	return "Downloaded " + strs.Count(len(names), "pet") + " again.", nil
}

// drawing checks that the last terminal to show the pet supports the method that the Rendering setting forces.
func (c checks) drawing(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(petconfig.Enabled) {
		return nil, nil
	}
	asked := strings.ToLower(strings.TrimSpace(cfg.GetString(petconfig.Drawing)))
	ways, forced := asks[asked]
	drawing, seen := c.pets.Drawn(cfg.Profile())
	if !forced || !seen {
		return nil, nil
	}
	if slices.ContainsFunc(drawing.Draws, func(way string) bool { return slices.Contains(ways, way) }) {
		return []doctor.Finding{{Status: doctor.Good, Text: "The last terminal to show the pet supports its rendering", Detail: asked}}, nil
	}
	terminal := drawing.Terminal
	if terminal == "" {
		terminal = "an unknown terminal"
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "The last terminal to show the pet does not support " + asked,
		Detail: terminal + ", drawn in text blocks", Key: "unsupported",
		Fix: "Set Rendering to Automatic in /settings, under Pet, or use a terminal that supports " + asked + ".",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Change(petconfig.Drawing, pictures.Auto); err != nil {
				return "", err
			}
			return "Set Rendering to Automatic.", nil
		}}}, nil
}
