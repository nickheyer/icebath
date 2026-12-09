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

// holding is a feature that writes into the folders of profiles. It records each hold that an act asks of it, whether the folder of a
// renamed profile had moved as the last hold began and ended, and whether a hold was held while the act had it move or delete what it
// keeps
type holding struct {
	// from and to are the folders of a renamed profile before and after the rename
	from, to string
	holds    [][]string
	released int
	// before is set when the old folder was there and the new one was not as the last hold began, after when the old folder was gone and
	// the new one there as the last hold ended
	before, after bool
	// inside has an entry for each Move and Delete, set when a hold was held while it ran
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

// profilesIn returns the profiles of a new settings folder that has the profiles work and spare beside the default one, with a holding
// feature registered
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

// sameHolds reports whether the holds are the lists of profiles in want, in order
func sameHolds(holds, want [][]string) bool {
	return slices.EqualFunc(holds, want, slices.Equal[[]string])
}

// A rename holds what the features write into the folders once, with the name of the profile, from before its folder moves until every
// feature moved what it keeps, and lets go once the folder moved
func TestRenameHoldsTheFiles(t *testing.T) {
	p, cfg, h := profilesIn(t)
	h.from, h.to = cfg.ProfileDir("work"), cfg.ProfileDir("job")
	if _, err := p.Rename("work", "job", Asking{}); err != nil {
		t.Fatal(err)
	}
	if !sameHolds(h.holds, [][]string{{"work"}}) || h.released != 1 {
		t.Fatalf("the rename took the holds %v and let go %d times, want one hold of work", h.holds, h.released)
	}
	if !h.before || !h.after {
		t.Fatalf("the folder was in place as the hold began %v and had moved as it ended %v, want both", h.before, h.after)
	}
	if !slices.Equal(h.inside, []bool{true}) {
		t.Fatalf("the feature moved what it keeps under a hold %v, want once under the hold", h.inside)
	}
}

// A create holds nothing, a restore over profiles holds the files once for all of them while it writes, and a delete holds them once
// with its name while every feature removes what it keeps and the folder goes
func TestActsHoldTheFiles(t *testing.T) {
	p, cfg, h := profilesIn(t)
	if _, err := p.Hold([]string{"fresh"}, Asking{}, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(h.holds) != 0 {
		t.Fatalf("a create took the holds %v", h.holds)
	}
	during := false
	if _, err := p.Hold([]string{"work", "spare"}, Asking{}, func() error {
		during = len(h.holds) > h.released
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !during || !sameHolds(h.holds, [][]string{{"work", "spare"}}) || h.released != 1 {
		t.Fatalf("a restore over two profiles held the files while it wrote %v, with the holds %v let go %d times", during, h.holds, h.released)
	}
	if _, err := p.Delete("spare", Asking{}); err != nil {
		t.Fatal(err)
	}
	if !sameHolds(h.holds, [][]string{{"work", "spare"}, {"spare"}}) || h.released != 2 {
		t.Fatalf("the delete left the holds %v let go %d times, want one more hold of spare", h.holds, h.released)
	}
	if !slices.Equal(h.inside, []bool{true}) {
		t.Fatalf("the feature removed what it keeps under a hold %v, want once under the hold", h.inside)
	}
	if fsx.Lexists(cfg.ProfileDir("spare")) {
		t.Fatal("the folder of the deleted profile is still there")
	}
}

// ackedBy returns how far the process with the key said it stopped its work for the acts asked of it
func ackedBy(t *testing.T, dir, key string) int64 {
	t.Helper()
	for _, process := range running.List(dir) {
		if process.Key == key {
			return process.Acked
		}
	}
	t.Fatalf("the process %s has no record", key)
	return 0
}

// A process that follows an act of another process on several profiles stops its work on each of them and says so for the last, which
// the acting process waits for. It holds what it writes into the folders of profiles once while the act is under way, and lets go once it
// followed the act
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
	// set writes the act of the other process on work and spare into the journal in the state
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
		t.Fatalf("the follower said it stopped its work for the act %d, want the last act 2", acked)
	}
	if !p.Halted("work") || !p.Halted("spare") {
		t.Fatal("the follower starts new work on a profile under the act")
	}
	if !sameHolds(h.holds, [][]string{{"work"}}) || h.released != 0 {
		t.Fatalf("while the act is under way the follower took the holds %v and let go %d times, want one hold kept", h.holds, h.released)
	}
	// A look at the journal while the act is still under way keeps the one hold
	follow()
	if len(h.holds) != 1 || h.released != 0 {
		t.Fatalf("a second look took the holds %v and let go %d times", h.holds, h.released)
	}
	set(actDone)
	follow()
	if len(h.holds) != 1 || h.released != 1 {
		t.Fatalf("once the act was done the follower took the holds %v and let go %d times, want the one hold let go", h.holds, h.released)
	}
	if p.Halted("work") || p.Halted("spare") {
		t.Fatal("the profiles stayed halted after the act was followed")
	}
}
