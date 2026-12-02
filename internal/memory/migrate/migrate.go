package migrate

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type landers struct{}

// What another agent remembered, added to the agent's notes or to what it knows of the person: each entry once, within the limit of the
// file, an entry the scan of memory flags left out
func Register(host *migrate.Migrate) {
	host.Register(migrate.Landers{{Kind: migrate.Memory{}.Kind(), Plan: landers{}.plan, Land: landers{}.land, Undo: landers{}.undo}})
}

// File of memory the thing goes to
func target(v migrate.Memory) string {
	if v.User {
		return memory.User
	}
	return memory.Notes
}

// An entry as two entries that say the same are compared
func folded(entry string) string {
	return strings.ToLower(strings.Join(strings.Fields(entry), " "))
}

// Entries of the thing the file holds none of yet, each once, and those of them that fit within its limit after what it holds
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

func (landers) plan(_ context.Context, cfg *config.Config, thing migrate.Thing) migrate.Fit {
	v, _ := thing.Value.(migrate.Memory)
	store := memory.StoreOf(cfg)
	at := target(v)
	fit := migrate.Fit{To: memory.Title(at) + ", " + fsx.Tilde(store.Path(at))}
	if !store.Enabled(at) {
		fit.Note = memory.Title(at) + " is turned off for the agent's writes; what comes is kept and read all the same."
	}
	all, fitting := fresh(store, at, v.Entries)
	switch {
	case len(all) == 0:
		fit.State, fit.Does = migrate.Same, memory.Title(at)+" holds every entry already"
	case len(fitting) == 0:
		fit.State = migrate.Refused
		fit.Why = fmt.Sprintf("%s is full: none of its %s fits its limit of %s characters. Raise the limit in /settings memory, then "+
			"bring it in again.", memory.Title(at), strs.Count(len(all), "new entry"), strs.Thousands(store.Limit(at)))
	default:
		fit.State = migrate.Fresh
		fit.Does = "Adds " + strs.Count(len(fitting), "entry") + " to " + memory.Title(at)
		if left := len(all) - len(fitting); left > 0 {
			fit.Note = joined(fit.Note, fmt.Sprintf("%s more do not fit its limit of %s characters; raise it in /settings memory to bring "+
				"them in too.", strs.Count(left, "entry"), strs.Thousands(store.Limit(at))))
		}
	}
	return fit
}

// Two sentences as one text
func joined(a, b string) string {
	if a == "" {
		return b
	}
	return a + " " + b
}

func (landers) land(ctx context.Context, cfg *config.Config, thing migrate.Thing, _ migrate.Settle) (migrate.Landed, error) {
	v, _ := thing.Value.(migrate.Memory)
	store := memory.StoreOf(cfg)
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
				landed.Said += " " + strs.Count(len(flagged), "entry") + " the scan of memory flags stayed out."
			}
			return landed, nil
		case memory.Flagged:
			flagged = append(flagged, entries[result.At-1])
			entries = slices.Delete(entries, result.At-1, result.At)
		case memory.Full:
			entries = entries[:len(entries)-1]
		default:
			return migrate.Landed{}, fmt.Errorf("%s could not take the entries: %s.", memory.Title(at), strs.Filled(result.Detail, "it refused them"))
		}
	}
	return migrate.Landed{}, fmt.Errorf("No entry could come into %s: %s.", memory.Title(at), strs.Filled(strings.Join(flagged, "; "),
		"it has no room"))
}

// Takes out the entries the import added that are still there as it added them
func (landers) undo(ctx context.Context, cfg *config.Config, landed migrate.Landed, _ migrate.Earlier) (string, error) {
	store := memory.StoreOf(cfg)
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
	return "Took " + strs.Count(removed, "entry") + " out of " + memory.Title(landed.Name) + ".", nil
}
