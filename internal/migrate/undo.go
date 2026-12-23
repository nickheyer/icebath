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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Undo reverts an import by ID, or the latest import for source and place, preserving items modified locally since import.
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
		return Result{}, fmt.Errorf("Import %s not found in this profile.", id)
	case !ok:
		return Result{}, errors.New("No import from this source found in this profile to undo.")
	case imp.State == Undone:
		return Result{}, fmt.Errorf("Import %s has already been undone.", imp.ID)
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
	// Undo in reverse import order (for example, jobs before skills, models before providers).
	slices.SortFunc(keys, func(a, b string) int {
		if order := imp.Things[b].Turn - imp.Things[a].Turn; order != 0 {
			return order
		}
		if order := imp.Things[b].Kind.place() - imp.Things[a].Kind.place(); order != 0 {
			return order
		}
		return strings.Compare(b, a)
	})
	say(fmt.Sprintf("Undoing %s from %s...", strs.Count(len(keys), "item"), imp.Title), nil)
	for _, key := range keys {
		held := imp.Things[key]
		outcome := Outcome{Key: key, Title: held.Title, Kind: held.Kind}
		lander, ok := m.lander(held.Kind)
		if !ok || lander.Undo == nil {
			outcome.Said, outcome.Failed = "No undo handler is registered for this item type.", true
		} else if said, err := undone(ctx, cfg, lander, *held.Landed, earlier); err != nil {
			outcome.Said, outcome.Failed = strs.Sentence(err.Error()), true
		} else {
			outcome.Said = said
			held.Landed = nil
			imp.Things[key] = held
		}
		if outcome.Failed {
			result.Failed++
		}
		result.Outcomes = append(result.Outcomes, outcome)
		said := outcome
		say("", &said)
	}
	if result.Failed == 0 {
		imp.State, imp.Undone = Undone, time.Now().UTC()
	}
	record.put(imp)
	if err := m.keep(cfg, record); err != nil {
		return result, err
	}
	// Remove report.md and the import directory only when every item undid cleanly and no locally modified saved files remain.
	if result.Failed == 0 {
		if entries, err := os.ReadDir(result.Folder); err == nil && len(entries) == 1 && entries[0].Name() == reportName {
			os.Remove(filepath.Join(result.Folder, reportName))
		}
		os.Remove(result.Folder)
	}
	return result, nil
}

// Runs lander.Undo, converting panics into item errors.
func undone(ctx context.Context, cfg *config.Config, lander Lander, landed Landed, earlier Earlier) (said string, err error) {
	defer func() {
		if r := recover(); r != nil {
			said, err = "", fmt.Errorf("Undo panicked: %v", r)
		}
	}()
	return lander.Undo(ctx, cfg, landed, earlier)
}
