package migrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Import states stored in the profile record.
const (
	// Import is in progress or was interrupted.
	Running = "running"
	Done    = "done"
	// Import was undone.
	Undone = "undone"
)

// Record stores a profile's import history and renamed source directories.
type Record struct {
	Version int `json:"version"`
	// Timestamp when the startup import offer was shown.
	Offered time.Time `json:"offered,omitzero"`
	Imports []Import  `json:"imports"`
	// Source directories renamed by cleanup.
	Cleaned []Aside `json:"cleaned,omitempty"`
}

// Import records a single import run and its original options for future re-imports.
type Import struct {
	ID     string    `json:"id"`
	Source string    `json:"source"`
	Title  string    `json:"title"`
	Place  string    `json:"place"`
	At     time.Time `json:"at"`
	// Pre-import snapshot ID, or empty if none.
	Snapshot string            `json:"snapshot,omitempty"`
	With     []string          `json:"with,omitempty"`
	Without  []string          `json:"without,omitempty"`
	Preset   string            `json:"preset,omitempty"`
	Values   map[string]string `json:"values,omitempty"`
	Parts    []string          `json:"parts,omitempty"`
	Keys     bool              `json:"keys,omitempty"`
	Settle   Settle            `json:"settle,omitempty"`
	State    string            `json:"state"`
	// Per-item outcomes keyed by item key.
	Things map[string]Held `json:"things"`
	// Timestamp when this import was undone.
	Undone time.Time `json:"undone,omitzero"`
}

// Held records the outcome and state of one item in an import.
type Held struct {
	Kind  Kind   `json:"kind"`
	Title string `json:"title"`
	// Source digest when imported.
	Digest string `json:"digest"`
	// Excluded by user choice.
	Left bool `json:"left,omitempty"`
	// Recorded write details (nil if skipped, identical, or failed).
	Landed *Landed `json:"landed,omitempty"`
	// Failure reason if landing failed.
	Failed string `json:"failed,omitempty"`
	// 1-based import order used to undo items in reverse.
	Turn int `json:"turn,omitempty"`
}

// Aside records a source directory renamed by Clean.
type Aside struct {
	Source string    `json:"source"`
	Title  string    `json:"title"`
	From   string    `json:"from"`
	To     string    `json:"to"`
	At     time.Time `json:"at"`
}

// Current schema version for import records.
const recordVersion = 1

// Returns the path to cfg's import record file.
func recordPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), profile.ImportRecord)
}

// Returns the base directory holding per-import saved files.
func importsFolder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "migrate")
}

// Folder returns the directory for saved files belonging to import id.
func Folder(cfg *config.Config, id string) string {
	return filepath.Join(importsFolder(cfg), id)
}

// Read loads cfg's import record, returning an empty record if none exists.
func Read(cfg *config.Config) (Record, error) {
	data, err := os.ReadFile(recordPath(cfg))
	if errors.Is(err, fs.ErrNotExist) {
		return Record{Version: recordVersion}, nil
	}
	if err != nil {
		return Record{}, err
	}
	var record Record
	if err := json.Unmarshal(data, &record); err != nil {
		return Record{}, fmt.Errorf("Failed to parse import record %s: %s. Rename or remove it to start fresh.", recordPath(cfg), err)
	}
	return record, nil
}

// Writes the profile's import record with 0600 permissions.
func write(cfg *config.Config, record Record) error {
	record.Version = recordVersion
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(recordPath(cfg), append(data, '\n'), 0o600)
}

// Record.Of returns all imports matching source and place, oldest first.
func (r Record) Of(source, place string) []Import {
	var out []Import
	for _, i := range r.Imports {
		if i.Source == source && samePlace(i.Place, place) {
			out = append(out, i)
		}
	}
	return out
}

// Reports whether two source paths refer to the same location (empty matches only empty).
func samePlace(a, b string) bool {
	if a == "" || b == "" {
		return a == b
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// Standing merges item records across active imports for source and place, newest overriding older.
func (r Record) Standing(source, place string) map[string]Held {
	out := map[string]Held{}
	for _, i := range r.Of(source, place) {
		if i.State == Undone {
			continue
		}
		for key, held := range i.Things {
			if before, ok := out[key]; ok && held.Landed == nil && held.Failed == "" && !held.Left {
				// Preserve Landed metadata from the earlier import that originally wrote this item.
				held.Landed = before.Landed
			}
			out[key] = held
		}
	}
	return out
}

// Last returns the most recent non-undone import for source and place.
func (r Record) Last(source, place string) (Import, bool) {
	imports := r.Of(source, place)
	for i := len(imports) - 1; i >= 0; i-- {
		if imports[i].State != Undone {
			return imports[i], true
		}
	}
	return Import{}, false
}

// Upserts i in the record by ID.
func (r *Record) put(i Import) {
	at := slices.IndexFunc(r.Imports, func(each Import) bool { return each.ID == i.ID })
	if at < 0 {
		r.Imports = append(r.Imports, i)
		return
	}
	r.Imports[at] = i
}

// Import looks up an import by ID.
func (r Record) Import(id string) (Import, bool) {
	at := slices.IndexFunc(r.Imports, func(each Import) bool { return each.ID == id })
	if at < 0 {
		return Import{}, false
	}
	return r.Imports[at], true
}

// Places returns the latest import for each unique source and place, newest first.
func (r Record) Places() []Import {
	var out []Import
	for i := len(r.Imports) - 1; i >= 0; i-- {
		each := r.Imports[i]
		if !slices.ContainsFunc(out, func(o Import) bool { return o.Source == each.Source && samePlace(o.Place, each.Place) }) {
			out = append(out, each)
		}
	}
	return out
}
