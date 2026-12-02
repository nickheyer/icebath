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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// States of an import as the record keeps it
const (
	// Things are being taken in, or the import was cut short while they were
	Running = "running"
	Done    = "done"
	// Taken back
	Undone = "undone"
)

// What a profile brought in from other agent programs, which a profile that keeps syncing them holds a copy of
type Record struct {
	Version int `json:"version"`
	// When the profile was told of the setups found at its first start, zero before
	Offered time.Time `json:"offered,omitzero"`
	Imports []Import  `json:"imports"`
	// Folders of programs put aside at the person's ask
	Cleaned []Aside `json:"cleaned,omitempty"`
}

// One import into a profile, with what the person asked of it so a later import asks the same
type Import struct {
	ID     string    `json:"id"`
	Source string    `json:"source"`
	Title  string    `json:"title"`
	Place  string    `json:"place"`
	At     time.Time `json:"at"`
	// Which snapshot was taken before it, empty for none
	Snapshot string            `json:"snapshot,omitempty"`
	With     []string          `json:"with,omitempty"`
	Without  []string          `json:"without,omitempty"`
	Preset   string            `json:"preset,omitempty"`
	Values   map[string]string `json:"values,omitempty"`
	Parts    []string          `json:"parts,omitempty"`
	Keys     bool              `json:"keys,omitempty"`
	Settle   Settle            `json:"settle,omitempty"`
	State    string            `json:"state"`
	// What the import did with each thing it saw, by the thing's key
	Things map[string]Held `json:"things"`
	// When it was taken back
	Undone time.Time `json:"undone,omitzero"`
}

// What an import did with one thing
type Held struct {
	Kind  Kind   `json:"kind"`
	Title string `json:"title"`
	// What the thing was at its source as the import saw it, summed up
	Digest string `json:"digest"`
	// The person left it
	Left bool `json:"left,omitempty"`
	// What landing it did, nil for one left, one held already and one that failed
	Landed *Landed `json:"landed,omitempty"`
	// Why it failed
	Failed string `json:"failed,omitempty"`
	// Place of it among the things the import landed, from 1, which an undo goes back through last first
	Turn int `json:"turn,omitempty"`
}

// A program's folder put aside at the person's ask
type Aside struct {
	Source string    `json:"source"`
	Title  string    `json:"title"`
	From   string    `json:"from"`
	To     string    `json:"to"`
	At     time.Time `json:"at"`
}

// Version of the record this build writes
const recordVersion = 1

// Path of the record of the profile of the settings
func recordPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), profile.ImportRecord)
}

// Folder the imports of the profile keep files for the person in, one folder for each import
func importsFolder(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "migrate")
}

// Where one import of the profile of the settings keeps files for the person
func Folder(cfg *config.Config, id string) string {
	return filepath.Join(importsFolder(cfg), id)
}

// Reads the record of the profile of the settings, an empty one when it has none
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
		return Record{}, fmt.Errorf("The record of imports %s can't be read: %s. Move it aside to start a new one.", recordPath(cfg), err)
	}
	return record, nil
}

// Writes the record of the profile of the settings, the owner alone reading it
func write(cfg *config.Config, record Record) error {
	record.Version = recordVersion
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(recordPath(cfg), append(data, '\n'), 0o600)
}

// Imports of the source from the place, oldest first
func (r Record) Of(source, place string) []Import {
	var out []Import
	for _, i := range r.Imports {
		if i.Source == source && samePlace(i.Place, place) {
			out = append(out, i)
		}
	}
	return out
}

// Whether two places are one, a pasted reply only the same as another
func samePlace(a, b string) bool {
	if a == "" || b == "" {
		return a == b
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// What the profile holds of the source and place as its imports left it: the things of every import not taken back, a later one over an
// earlier, each with the import that did it
func (r Record) Standing(source, place string) map[string]Held {
	out := map[string]Held{}
	for _, i := range r.Of(source, place) {
		if i.State == Undone {
			continue
		}
		for key, held := range i.Things {
			if before, ok := out[key]; ok && held.Landed == nil && held.Failed == "" && !held.Left {
				// Held already as an earlier import left it: what that import did stands
				held.Landed = before.Landed
			}
			out[key] = held
		}
	}
	return out
}

// The newest import of the source and place that is not taken back, false for none
func (r Record) Last(source, place string) (Import, bool) {
	imports := r.Of(source, place)
	for i := len(imports) - 1; i >= 0; i-- {
		if imports[i].State != Undone {
			return imports[i], true
		}
	}
	return Import{}, false
}

// Sets the import of its id in the record, adding it when the record has none of that id
func (r *Record) put(i Import) {
	at := slices.IndexFunc(r.Imports, func(each Import) bool { return each.ID == i.ID })
	if at < 0 {
		r.Imports = append(r.Imports, i)
		return
	}
	r.Imports[at] = i
}

// Finds the import of the id, false for none
func (r Record) Import(id string) (Import, bool) {
	at := slices.IndexFunc(r.Imports, func(each Import) bool { return each.ID == id })
	if at < 0 {
		return Import{}, false
	}
	return r.Imports[at], true
}

// Every place the imports of the record came from, each source and place once, the newest import of each first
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
