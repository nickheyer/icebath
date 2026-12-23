package migrate

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// TestAPlaceStandsWhileAnImportFromItIsNotUndone verifies that a place whose newest import was undone, while the import before it
// was not, is still listed with that earlier import by Found, Recorded and Standings, so it can be seen and undone in turn; and that
// a place with every import undone is not.
func TestAPlaceStandsWhileAnImportFromItIsNotUndone(t *testing.T) {
	cfg := testMigrateConfig(t)
	m := New(cfg, nil, nil)
	m.Register(Sources{{Name: "pasted", Title: "Pasted app", Pasted: true, Find: func(*config.Config) []Place { return nil },
		Read: func(context.Context, *config.Config, Place, Ask) (Setup, error) { return Setup{}, nil }}})
	at := time.Now().UTC()
	gone := filepath.Join(t.TempDir(), "gone")
	if err := write(cfg, Record{Imports: []Import{
		{ID: "first", Source: "pasted", Title: "Pasted app", Place: "", At: at, State: Done, Things: map[string]Held{}},
		{ID: "second", Source: "pasted", Title: "Pasted app", Place: "", At: at.Add(time.Minute), State: Undone, Undone: at.Add(2 * time.Minute),
			Things: map[string]Held{}},
		{ID: "only", Source: "pasted", Title: "Pasted app", Place: gone, At: at, State: Undone, Undone: at.Add(time.Minute),
			Things: map[string]Held{}},
	}}); err != nil {
		t.Fatal(err)
	}
	for name, list := range map[string]func(*config.Config) []Found{"Found": m.Found, "Recorded": m.Recorded} {
		found := list(cfg)
		if len(found) != 1 || len(found[0].Places) != 1 || found[0].Places[0].Place.Path != "" || found[0].Places[0].Last.ID != "first" {
			t.Errorf("%s = %+v, want the pasted place alone, with the import not undone", name, found)
		}
	}
	standings, err := m.Standings(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(standings) != 1 || standings[0].Import.ID != "first" {
		t.Errorf("Standings = %+v, want the pasted place alone, with the import not undone", standings)
	}
}

// TestAgainOfAPastedExportReadsNothingElse verifies that re-importing an import of a pasted export is refused, where it would otherwise
// search for the program's files and import whatever it found there as if it were the export.
func TestAgainOfAPastedExportReadsNothingElse(t *testing.T) {
	cfg := testMigrateConfig(t)
	m := New(cfg, nil, nil)
	var searched, read atomic.Int32
	downloads := t.TempDir()
	m.Register(Sources{{Name: "pasted", Title: "Pasted app", Pasted: true,
		Find: func(*config.Config) []Place {
			searched.Add(1)
			return []Place{{Path: downloads, Label: "exports in Downloads"}}
		},
		Read: func(context.Context, *config.Config, Place, Ask) (Setup, error) {
			read.Add(1)
			return Setup{}, nil
		}}})
	if err := write(cfg, Record{Imports: []Import{{ID: "pasted-1", Source: "pasted", Title: "Pasted app", Place: "", At: time.Now().UTC(),
		State: Done, Things: map[string]Held{}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Again(t.Context(), cfg, "pasted", "", false, nil); !errors.Is(err, errPasted) {
		t.Errorf("Again of a pasted export = %v, want %v", err, errPasted)
	}
	if searched.Load() != 0 || read.Load() != 0 {
		t.Errorf("Again of a pasted export searched %d times and read %d times, want neither", searched.Load(), read.Load())
	}
}
