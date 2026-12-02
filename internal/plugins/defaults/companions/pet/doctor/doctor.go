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
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Ways of drawing a setting may ask for, by the names a window reports the ways its terminal draws under
var asks = map[string][]string{petconfig.DrawKitty: {"kitty", "kitty placed"}, petconfig.DrawITerm: {"iterm2"}, petconfig.DrawSixel: {"sixel"}}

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
		{Name: "pet.hatches", Title: "Pets being hatched", Area: doctor.AreaStorage, Order: 81, Run: c.hatching},
		{Name: "pet.drawing", Title: "How the pet is drawn", Area: doctor.AreaSettings, Order: 80, Run: c.drawing},
	}
}

// Hatches of the profile left halfway: one icebath stopped while it drew, one that failed keeping the pictures it paid for, a pet made
// and never kept. Going on draws more pictures, which cost money, so only the person goes on
func (c checks) hatching(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var findings []doctor.Finding
	for _, it := range c.hatches.List(cfg.Profile()) {
		key := "hatch/" + it.ID
		switch it.State {
		case hatchery.Stopped:
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "A hatch stopped while it was drawn", Detail: it.Title, Key: key,
				Fix: "Go on with it in /hatch, which draws what it lacks, or let it go there."})
		case hatchery.Failed:
			findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "A hatch failed", Detail: it.Title + ": " + it.Error, Key: key,
				Fix: "Try it again in /hatch, or let it go there."})
		case hatchery.Ready:
			findings = append(findings, doctor.Finding{Status: doctor.Note, Text: "A hatched pet waits to be kept", Detail: it.Title, Key: key,
				Fix: "Keep it or let it go in /hatch."})
		}
	}
	return findings, nil
}

// Whether every installed pet reads and draws, the pet the profile chose is installed, and the downloaded pets a restore left out are back
func (c checks) files(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if err := c.pets.Readable(); err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The folder of the pets can't be read", Detail: doctor.Said(err),
			Fix: "Make " + c.pets.Dir() + " readable by the user icebath runs as.", Key: "folder"}}, nil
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
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Downloaded pets are gone from their folder", Detail: strings.Join(names, ", "),
			Fix: "Repair downloads them again, from the index or the address each came from.", Key: "missing",
			Repair: func(ctx context.Context) (string, error) { return c.refetch(ctx, cfg, names) }})
	}
	if name := strings.TrimSpace(cfg.GetString(petconfig.Chosen)); name != "" {
		if _, err := c.pets.Find(name); err != nil {
			findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The pet the profile shows is not installed", Detail: name,
				Fix: "Pick another pet in /pets, or install " + name + " again.", Key: "chosen"})
		}
	}
	if len(findings) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: "The installed pets read and draw", Detail: strs.Count(len(pets), "pet")}}, nil
	}
	return findings, nil
}

// A pet that does not read: one that was downloaded is downloaded again by a repair; one of the person's own only they can mend
func (c checks) broken(cfg *config.Config, name, dir, why string) doctor.Finding {
	finding := doctor.Finding{Status: doctor.Warn, Text: "The pet " + name + " can't be drawn", Detail: why, Key: "broken/" + name,
		Fix: "Remove it in /pets, or put back the files of " + dir + "."}
	if _, downloaded := c.pets.Source(name); downloaded {
		finding.Fix = "Repair downloads it again."
		finding.Repair = func(ctx context.Context) (string, error) { return c.refetch(ctx, cfg, []string{name}) }
	}
	return finding
}

// Downloads the pets of the names again, saying how many came back
func (c checks) refetch(ctx context.Context, cfg *config.Config, names []string) (string, error) {
	var failed []string
	for _, name := range names {
		if _, err := c.pets.Refetch(ctx, cfg, name); err != nil {
			failed = append(failed, name+": "+doctor.Said(err))
		}
	}
	if len(failed) > 0 {
		return "", fmt.Errorf("Some pets could not be downloaded again. %s", strings.Join(failed, "; "))
	}
	return "Downloaded " + strs.Count(len(names), "pet") + " again.", nil
}

// Whether the way the pet is set to be drawn is one the last window to show it can draw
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
		return []doctor.Finding{{Status: doctor.Good, Text: "The terminal of the last window draws the pet as it is set to", Detail: asked}}, nil
	}
	terminal := drawing.Terminal
	if terminal == "" {
		terminal = "an unknown terminal"
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "The pet is set to be drawn with " + asked + ", which the last window to show it does not draw",
		Detail: terminal + ", drawn in text blocks", Key: "unsupported",
		Fix: "Set Drawn with to Automatic in /pets, or show icebath in a terminal that draws " + asked + ".",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Change(petconfig.Drawing, petconfig.DrawAuto); err != nil {
				return "", err
			}
			return "Set Drawn with to Automatic.", nil
		}}}, nil
}
