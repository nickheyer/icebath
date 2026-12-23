package hatchery

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/hooks"
)

// keep writes the record of a hatch of the default profile into h's folder.
func keep(t *testing.T, h *Hatchery, it Hatch) {
	t.Helper()
	it.Profile = "default"
	if err := os.MkdirAll(h.folder(it.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(it)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.folder(it.ID), record), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestOnlyStateMovesAreTold checks that progress within a state raises no hatch change, a move to another state does, a swept hatch
// is told as gone, and no hatch starts once the hatchery closed.
func TestOnlyStateMovesAreTold(t *testing.T) {
	changes := hooks.NewChanges()
	var told []hooks.Change
	stop := changes.Listen(func(change hooks.Change) { told = append(told, change) })
	defer stop()
	h := &Hatchery{dir: t.TempDir(), changes: changes, runs: map[string]*run{}, changed: make(chan struct{}), lost: map[string]string{}}
	const id, old = "0123456789abcdef", "fedcba9876543210"
	keep(t, h, Hatch{ID: id, Title: "Fox", State: Picking, Drawn: []int{0}, Picked: -1, Updated: time.Now()})
	if _, err := h.change(id, func(it *Hatch) { it.Images++; it.Step = "Drew one more picture." }); err != nil || len(told) != 0 {
		t.Fatalf("progress within a state: %v, told %v, want nothing told", err, told)
	}
	if _, err := h.change(id, func(it *Hatch) { it.State = Ready }); err != nil || len(told) != 1 {
		t.Fatalf("a move to ready: %v, told %v, want one hatch change", err, told)
	}
	if told[0].Topic != hooks.ChangedHatches || told[0].Profile != "default" || strings.Join(told[0].IDs, ",") != id {
		t.Errorf("the move was told as %+v, want the hatches topic, profile default and the hatch's ID", told[0])
	}
	keep(t, h, Hatch{ID: old, Title: "Owl", State: Kept, Picked: 0, Updated: time.Now().Add(-2 * endedKept)})
	h.List("default")
	if len(told) != 2 || told[1].Topic != hooks.ChangedHatches || strings.Join(told[1].IDs, ",") != old {
		t.Errorf("after the sweep told %v, want the swept hatch told", told)
	}
	h.Close()
	if _, err := h.run(nil, id, func() (Hatch, error) { return Hatch{}, nil }, nil); err == nil {
		t.Error("a hatch started after Close")
	}
}

// TestSaidNamesWhatComesNext checks the sentence and the phase progress of a hatch in each state that waits for the person.
func TestSaidNamesWhatComesNext(t *testing.T) {
	for _, c := range []struct {
		it          Hatch
		said        string
		done, total int
	}{
		{Hatch{Title: "Fox", State: Drawing, Looks: 3, Drawn: []int{0}, Picked: -1}, "Drawing looks for Fox: 1 of 3.", 1, 3},
		{Hatch{Title: "Fox", State: Picking, Looks: 1, Drawn: []int{2}, Picked: -1},
			"A look for Fox is ready. Hatch it with /hatch pick 3, or draw another with /hatch another.", 1, 1},
		{Hatch{Title: "Fox", State: Hatching, Picked: 0, Done: 2, Total: 9}, "Drawing moves for Fox: 2 of 9.", 2, 9},
		{Hatch{Title: "Fox", State: Ready, Picked: 0, Done: 9, Total: 9},
			"Fox hatched. Keep it with /hatch keep, or discard it with /hatch discard.", 9, 9},
		{Hatch{Title: "Fox", State: Failed, Picked: 0, Error: "the service refused"},
			"Hatching Fox failed: The service refused. Continue it with /hatch resume, or discard it with /hatch discard.", 0, 0},
		{Hatch{Title: "Fox", State: Kept, Pet: "fox", Picked: 0}, "Fox hatched and was kept as the pet fox.", 0, 0},
	} {
		if got := c.it.Said(); got != c.said {
			t.Errorf("Said in %s = %q, want %q", c.it.State, got, c.said)
		}
		if done, total := c.it.Progress(); done != c.done || total != c.total {
			t.Errorf("Progress in %s = %d of %d, want %d of %d", c.it.State, done, total, c.done, c.total)
		}
	}
	if got := (Hatch{Title: "Fox", State: Ready, Images: 1}).Summary(); !strings.HasSuffix(got, " 1 picture drawn.") {
		t.Errorf("Summary = %q, want the pictures drawn at its end", got)
	}
}
