package profile

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// holding is a mock Freezer/Mover/Registrant that records profile freeze calls and verifies directory state at freeze boundaries.
type holding struct {
	// from and to are the profile directories before and after a rename.
	from, to string
	holds    [][]string
	released int
	// before is true if the source directory existed and target did not when the last freeze began,
	// and after is true if the source was gone and target existed when the last freeze ended.
	before, after bool
	// inside records whether a freeze was active during each Move and Delete call.
	inside []bool
}

func (h *holding) Delete(string) error {
	h.inside = append(h.inside, len(h.holds) > h.released)
	return nil
}

func (h *holding) Move(string, string) ([]string, error) {
	h.inside = append(h.inside, len(h.holds) > h.released)
	return nil, nil
}

func (h *holding) Freeze(profiles []string) (release func()) {
	h.holds = append(h.holds, slices.Clone(profiles))
	h.before = fsx.IsDir(h.from) && !fsx.Lexists(h.to)
	return func() {
		h.released++
		h.after = !fsx.Lexists(h.from) && fsx.IsDir(h.to)
	}
}

// profilesIn creates a Profiles manager in a temporary config directory with work and spare profiles and a holding mock.
func profilesIn(t *testing.T) (*Profiles, *config.Config, *holding) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	p := New(cfg)
	h := &holding{}
	p.Register(h)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{Default, "work", "spare"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return p, cfg, h
}

// sameHolds reports whether holds matches want in order.
func sameHolds(holds, want [][]string) bool {
	return slices.EqualFunc(holds, want, slices.Equal[[]string])
}

// Verify rename freezes writes across the directory move and feature migration, then releases the freeze.
func TestRenameHoldsTheFiles(t *testing.T) {
	p, cfg, h := profilesIn(t)
	h.from, h.to = cfg.ProfileDir("work"), cfg.ProfileDir("job")
	if _, err := p.Rename("work", "job", Asking{}); err != nil {
		t.Fatal(err)
	}
	if !sameHolds(h.holds, [][]string{{"work"}}) || h.released != 1 {
		t.Fatalf("rename recorded freezes %v and %d releases, want 1 freeze for [work]", h.holds, h.released)
	}
	if !h.before || !h.after {
		t.Fatalf("directory state before=%v, after=%v; want both true", h.before, h.after)
	}
	if !slices.Equal(h.inside, []bool{true}) {
		t.Fatalf("Move called under freeze=%v, want [true]", h.inside)
	}
}

// Verify create skips freezing, restore freezes all target profiles together, and delete freezes the deleted profile.
func TestActsHoldTheFiles(t *testing.T) {
	p, cfg, h := profilesIn(t)
	if _, err := p.Hold([]string{"fresh"}, Asking{}, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(h.holds) != 0 {
		t.Fatalf("create unexpectedly recorded freezes %v", h.holds)
	}
	during := false
	if _, err := p.Hold([]string{"work", "spare"}, Asking{}, func() error {
		during = len(h.holds) > h.released
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !during || !sameHolds(h.holds, [][]string{{"work", "spare"}}) || h.released != 1 {
		t.Fatalf("restore freeze active=%v, freezes=%v, releases=%d, want active=true, freezes=[work spare], releases=1", during, h.holds, h.released)
	}
	if _, err := p.Delete("spare", Asking{}); err != nil {
		t.Fatal(err)
	}
	if !sameHolds(h.holds, [][]string{{"work", "spare"}, {"spare"}}) || h.released != 2 {
		t.Fatalf("delete left freezes=%v, releases=%d, want spare added and 2 releases", h.holds, h.released)
	}
	if !slices.Equal(h.inside, []bool{true}) {
		t.Fatalf("Delete called under freeze=%v, want [true]", h.inside)
	}
	if fsx.Lexists(cfg.ProfileDir("spare")) {
		t.Fatal("deleted profile directory still exists")
	}
}

// ackedBy returns the acknowledged sequence number recorded for the process with key.
func ackedBy(t *testing.T, dir, key string) int64 {
	t.Helper()
	for _, process := range running.List(dir) {
		if process.Key == key {
			return process.Acked
		}
	}
	t.Fatalf("missing process record for %s", key)
	return 0
}

// Verifies a follower stops work across all profiles in a peer operation, acknowledges the last sequence number,
// maintains a single write freeze while pending, and releases it once done.
func TestFollowingHoldsTheFilesUntilTheActIsDone(t *testing.T) {
	p, cfg, h := profilesIn(t)
	self, err := running.Join(cfg.Dir(), running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	p.Running(self)
	other, err := running.Join(cfg.Dir(), running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	// set writes the peer operation on work and spare with the given state.
	set := func(state string) {
		t.Helper()
		if err := fsx.UpdateJSON(p.journalPath(), 0o600, func(j *journal) error {
			j.Next = 3
			j.Acts = []act{
				{Seq: 1, Kind: actReplace, Profile: "work", State: state, By: other.Key(), At: time.Now()},
				{Seq: 2, Kind: actReplace, Profile: "spare", State: state, By: other.Key(), At: time.Now()},
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	follow := func() {
		p.acting.Lock()
		defer p.acting.Unlock()
		p.catchUp()
	}
	set(actAsked)
	follow()
	if acked := ackedBy(t, cfg.Dir(), self.Key()); acked != 2 {
		t.Fatalf("follower acked=%d, want 2", acked)
	}
	if !p.Halted("work") || !p.Halted("spare") {
		t.Fatal("follower did not halt profiles during pending operation")
	}
	if !sameHolds(h.holds, [][]string{{"work", "spare"}}) || h.released != 0 {
		t.Fatalf("while pending, follower recorded freezes=%v, releases=%d, want 1 active freeze for [work spare]", h.holds, h.released)
	}
	// Re-reading the journal while still pending keeps the existing freeze.
	follow()
	if len(h.holds) != 1 || h.released != 0 {
		t.Fatalf("second catchUp recorded freezes=%v, releases=%d, want unchanged", h.holds, h.released)
	}
	set(actDone)
	follow()
	if len(h.holds) != 1 || h.released != 1 {
		t.Fatalf("after completion, freezes=%v, releases=%d, want 1 freeze and 1 release", h.holds, h.released)
	}
	if p.Halted("work") || p.Halted("spare") {
		t.Fatal("profiles remained halted after operation completed")
	}
}
