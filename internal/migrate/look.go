package migrate

import (
	"context"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Refusal of bringing in again what was never brought in
var errNothing = errors.New("This profile brought nothing in from it yet, so there is nothing to bring in again. Bring it in first.")

// How a setup a profile brought in stands against its source now
type Standing struct {
	// Newest import of it not taken back
	Import Import
	// Why its source can't be read again, empty when it can
	Gone string
	// Things changed at the source since and untouched here, new at the source since, and changed at the source and here too
	Changed, Fresh, Edited int
}

// Whether the source changed since it was brought in
func (s Standing) Moved() bool {
	return s.Changed+s.Fresh+s.Edited > 0
}

// What the person asked of an import, asked again of its source
func AskOf(imp Import) Ask {
	return Ask{Source: imp.Source, Place: imp.Place, With: imp.With, Without: imp.Without, Preset: imp.Preset, Values: imp.Values,
		Parts: imp.Parts, Keys: imp.Keys, Settle: imp.Settle}
}

// Every setup the profile of the settings brought in and did not take back, newest first, each read again from its source and set against
// what its imports did, so a source that changed since is seen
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
			standing.Gone = "It came from a reply pasted, which is not read again."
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

// Brings in again what changed at the source and place of the newest import of them into the profile of the settings, as the person asked
// of it then: what is unchanged is left, what changed there and is untouched here comes over what the import left, what changed here too
// stays as it is. Anyway goes on while the program runs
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
