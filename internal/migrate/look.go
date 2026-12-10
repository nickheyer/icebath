package migrate

import (
	"context"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Returned when re-importing a source that has not been imported yet.
var errNothing = errors.New("Nothing has been imported from this source into this profile yet. Run an initial import first.")

// Standing compares an imported source against its current state on disk.
type Standing struct {
	// Latest active import for this source.
	Import Import
	// Reason the source could not be re-read, or empty if readable.
	Gone string
	// Counts of source changes since import: changed only at source, newly added at source, and modified in both places.
	Changed, Fresh, Edited int
}

// Moved reports whether any items changed or were added since the last import.
func (s Standing) Moved() bool {
	return s.Changed+s.Fresh+s.Edited > 0
}

// AskOf reconstructs an Ask from a recorded Import.
func AskOf(imp Import) Ask {
	return Ask{Source: imp.Source, Place: imp.Place, With: imp.With, Without: imp.Without, Preset: imp.Preset, Values: imp.Values,
		Parts: imp.Parts, Keys: imp.Keys, Settle: imp.Settle}
}

// Standings checks each active imported source in cfg for upstream changes, newest first.
func (m *Migrate) Standings(ctx context.Context, cfg *config.Config) ([]Standing, error) {
	record, err := Read(cfg)
	if err != nil {
		return nil, err
	}
	var out []Standing
	for _, imp := range record.Places() {
		if imp.State == Undone {
			continue
		}
		last, _ := record.Last(imp.Source, imp.Place)
		standing := Standing{Import: last}
		switch {
		case last.Place == "":
			standing.Gone = "Imported from pasted text, which cannot be re-read."
		default:
			plan, err := m.Plan(ctx, cfg, AskOf(last))
			if err != nil {
				standing.Gone = err.Error()
				break
			}
			for _, item := range plan.Items {
				switch {
				case item.Again == Changed && item.Comes():
					standing.Changed++
				case item.Again == Edited:
					standing.Edited++
				case item.Again == First && item.Comes():
					standing.Fresh++
				}
			}
		}
		out = append(out, standing)
	}
	return out, nil
}

// Again re-imports changes from source and place using the original options. Upstream updates overwrite untouched items;
// locally edited items are preserved. Set anyway to ignore running processes.
func (m *Migrate) Again(ctx context.Context, cfg *config.Config, source, place string, anyway bool, say Progress) (Result, error) {
	record, err := Read(cfg)
	if err != nil {
		return Result{}, err
	}
	last, ok := record.Last(source, place)
	if !ok {
		return Result{}, errNothing
	}
	ask := AskOf(last)
	ask.Anyway = anyway
	return m.Apply(ctx, cfg, ask, "", say)
}
