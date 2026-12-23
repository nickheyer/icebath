package migrate

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type landers struct {
	memory *memory.Memory
}

// Register registers the migration lander for importing external memory entries into Notes or About you.
func Register(host *migrate.Migrate, mh ...*memory.Memory) {
	var m *memory.Memory
	if len(mh) > 0 {
		m = mh[0]
	}
	l := landers{memory: m}
	host.Register(migrate.Landers{{Kind: migrate.Memory{}.Kind(), Plan: l.plan, Land: l.land, Undo: l.undo}})
}

// target returns the memory target corresponding to v.
func target(v migrate.Memory) string {
	if v.User {
		return memory.User
	}
	return memory.Notes
}

// folded normalizes whitespace and case for duplicate detection.
func folded(entry string) string {
	return strings.ToLower(strings.Join(strings.Fields(entry), " "))
}

// fresh returns deduplicated new entries not yet in target and the subset that fits within the character limit.
func fresh(store *memory.Store, at string, entries []string) (all, fitting []string) {
	held, used := store.Held(at)
	known := map[string]bool{}
	for _, entry := range held {
		known[folded(entry)] = true
	}
	limit := store.Limit(at)
	gap := utf8.RuneCountInString(memory.Delimiter)
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		key := folded(entry)
		if key == "" || known[key] {
			continue
		}
		known[key] = true
		all = append(all, entry)
		size := utf8.RuneCountInString(entry)
		if used > 0 {
			size += gap
		}
		if used+size <= limit {
			fitting = append(fitting, entry)
			used += size
		}
	}
	return all, fitting
}

func (l landers) plan(_ context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Memory)
	store := l.memory.StoreOf(cfg)
	at := target(v)
	fit := migrate.Fit{To: memory.Title(at) + ", " + filepath.Clean(store.Path(at))}
	if !store.Enabled(at) {
		fit.Note = memory.Title(at) + " is off for agent writes. Imported entries are still stored and read."
	}
	all, fitting := fresh(store, at, v.Entries)
	switch {
	case len(all) == 0:
		fit.State, fit.Does = migrate.Same, memory.Title(at)+" already contains every entry"
	case len(fitting) == 0:
		fit.State = migrate.Refused
		fit.Why = fmt.Sprintf("%s is full: none of the %s fit within the %s-character limit. Increase the limit in /settings memory and retry.",
			memory.Title(at), strs.Count(len(all), "new entry"), strs.Thousands(store.Limit(at)))
	default:
		fit.State = migrate.Fresh
		fit.Does = "Adds " + strs.Count(len(fitting), "entry") + " to " + memory.Title(at)
		if left := len(all) - len(fitting); left > 0 {
			fit.Note = joined(fit.Note, fmt.Sprintf("%s more exceed the %s-character limit. Increase the limit in /settings memory to import them.",
				strs.Count(left, "entry"), strs.Thousands(store.Limit(at))))
		}
	}
	return fit
}

// joined concatenates two non-empty sentences with a space.
func joined(a, b string) string {
	if a == "" {
		return b
	}
	return a + " " + b
}

func (l landers) land(ctx context.Context, cfg *config.Config, thing migrate.Thing, _ migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Memory)
	store := l.memory.StoreOf(cfg)
	at := target(v)
	_, entries := fresh(store, at, v.Entries)
	var flagged []string
	for len(entries) > 0 {
		ops := make([]memory.Op, len(entries))
		for i, entry := range entries {
			ops[i] = memory.Op{Action: memory.OpAdd, Content: entry}
		}
		result, err := store.Apply(ctx, at, ops)
		if err != nil {
			return migrate.Landed{}, err
		}
		switch result.Problem {
		case memory.Fine:
			landed := migrate.Landed{Did: migrate.Merged, Name: at, Parts: entries,
				Said: "Added " + strs.Count(len(entries), "entry") + " to " + memory.Title(at) + "."}
			if len(flagged) > 0 {
				landed.Said += " Skipped " + strs.Count(len(flagged), "entry") + " flagged by safety scan."
			}
			return landed, nil
		case memory.Flagged:
			flagged = append(flagged, entries[result.At-1])
			entries = slices.Delete(entries, result.At-1, result.At)
		case memory.Full:
			entries = entries[:len(entries)-1]
		default:
			return migrate.Landed{}, fmt.Errorf("%s rejected the entries: %s.", memory.Title(at), strs.Filled(result.Detail, "unknown error"))
		}
	}
	return migrate.Landed{}, fmt.Errorf("no entries could be imported into %s: %s", memory.Title(at), strs.Filled(strings.Join(flagged, "; "),
		"insufficient space"))
}

// undo removes entries added by the import that remain unchanged on disk.
func (l landers) undo(ctx context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	store := l.memory.StoreOf(cfg)
	held := store.Entries(landed.Name)
	removed := 0
	for _, entry := range landed.Parts {
		if !slices.Contains(held, entry) {
			continue
		}
		result, err := store.Remove(ctx, landed.Name, entry)
		if err != nil {
			return "", err
		}
		if result.OK() {
			removed++
		}
	}
	return "Removed " + strs.Count(removed, "entry") + " from " + memory.Title(landed.Name) + ".", nil
}
