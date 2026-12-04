package migrate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Takes back an import into the profile of the settings, the one of the id, otherwise the newest of the source and place: what each thing
// of it did is undone by the feature that took it in, what changed here since is left as it is and said so
func (m *Migrate) Undo(ctx context.Context, cfg *config.Config, source, place, id string, say Progress) (Result, error) {
	if say == nil {
		say = func(string, *Outcome) {}
	}
	release, err := m.hold(cfg)
	if err != nil {
		return Result{}, err
	}
	defer release()
	record, err := Read(cfg)
	if err != nil {
		return Result{}, err
	}
	imp, ok := record.Import(id)
	if id == "" {
		imp, ok = record.Last(source, place)
	}
	switch {
	case !ok && id != "":
		return Result{}, fmt.Errorf("This profile has no import %s.", id)
	case !ok:
		return Result{}, errors.New("This profile has no import from it to undo.")
	case imp.State == Undone:
		return Result{}, fmt.Errorf("The import %s was taken back already.", imp.ID)
	}
	earlier := func(rel string) ([]byte, bool) {
		if imp.Snapshot == "" {
			return nil, false
		}
		data, err := m.backup.Earlier(imp.Snapshot, cfg.Profile(), rel)
		return data, err == nil
	}
	result := Result{ID: imp.ID, Profile: cfg.Profile(), Snapshot: imp.Snapshot, Folder: Folder(cfg, imp.ID)}
	keys := make([]string, 0, len(imp.Things))
	for key, held := range imp.Things {
		if held.Landed != nil {
			keys = append(keys, key)
		}
	}
	// What landed last goes first: jobs before the skills they load, the model before its provider, the account of a provider before the
	// provider the same import added
	slices.SortFunc(keys, func(a, b string) int {
		if order := imp.Things[b].Turn - imp.Things[a].Turn; order != 0 {
			return order
		}
		if order := imp.Things[b].Kind.place() - imp.Things[a].Kind.place(); order != 0 {
			return order
		}
		return strings.Compare(b, a)
	})
	say(fmt.Sprintf("Taking back %s of %s...", strs.Count(len(keys), "thing"), imp.Title), nil)
	for _, key := range keys {
		held := imp.Things[key]
		outcome := Outcome{Key: key, Title: held.Title, Kind: held.Kind}
		lander, ok := m.lander(held.Kind)
		if !ok || lander.Undo == nil {
			outcome.Said, outcome.Failed = "No icebath feature can undo it.", true
		} else if said, err := undone(ctx, cfg, lander, *held.Landed, earlier); err != nil {
			outcome.Said, outcome.Failed = strs.Sentence(err.Error()), true
		} else {
			outcome.Said = said
		}
		if outcome.Failed {
			result.Failed++
		}
		result.Outcomes = append(result.Outcomes, outcome)
		said := outcome
		say("", &said)
	}
	imp.State, imp.Undone = Undone, time.Now().UTC()
	record.put(imp)
	if err := write(cfg, record); err != nil {
		return result, err
	}
	// The folder of the import goes once what it kept for the user went with the undo, its account of the import with it. A kept file
	// that changed since stays, and the account beside it
	if entries, err := os.ReadDir(result.Folder); err == nil && len(entries) == 1 && entries[0].Name() == reportName {
		os.Remove(filepath.Join(result.Folder, reportName))
	}
	os.Remove(result.Folder)
	return result, nil
}

// What the lander's undo said, a panic of it said as the undo failing rather than ending the others
func undone(ctx context.Context, cfg *config.Config, lander Lander, landed Landed, earlier Earlier) (said string, err error) {
	defer func() {
		if r := recover(); r != nil {
			said, err = "", fmt.Errorf("icebath failed to take it back: %v", r)
		}
	}()
	return lander.Undo(ctx, cfg, landed, earlier)
}
