package checkpoints

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// recorded reports whether the agent write ledger of wd's project holds path.
func recorded(s *Store, wd, path string) bool {
	_, ok := s.ledger(hash(s.Project(wd)))[path]
	return ok
}

// TestKeptCommandIsRecordedWhenItEnds keeps the baseline of a command that went on running in the background, lets it write late.txt,
// and checks that late.txt reaches the ledger only once the command ends. It also checks that a command a subagent handed over is found
// under the session it was handed to, and that no record is left.
func TestKeptCommandIsRecordedWhenItEnds(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "before")
	checkpoint(t, s, wd, "before the command")
	stopped := func(string) bool { return false }
	baseline := s.Mark(t.Context(), wd)
	if baseline.Tree == "" {
		t.Fatal("Mark returned no baseline")
	}
	s.Keep(wd, baseline, "sess-1", "call-1")
	late := filepath.Join(wd, "late.txt")
	put(t, late, "late")
	if recorded(s, wd, late) {
		t.Fatal("late.txt is recorded while the command still runs")
	}
	s.Ended("sess-1", "call-1", stopped)
	if !recorded(s, wd, late) {
		t.Fatal("late.txt is not recorded after the command ended")
	}
	s.Keep(wd, s.Mark(t.Context(), wd), "sess-child", "call-2")
	handed := filepath.Join(wd, "handed.txt")
	put(t, handed, "handed")
	s.Ended("sess-parent", "call-2", stopped)
	if !recorded(s, wd, handed) {
		t.Fatal("handed.txt is not recorded after the handed-over command ended")
	}
	if left := s.records(); len(left) != 0 {
		t.Fatalf("records left after every command ended: %v", left)
	}
}

// TestSessionOverSettlesOnlyCommandsThatEnded keeps two background commands of one session, ends the session while one of them still
// runs, and checks that what changed is recorded for the one that ended while the other keeps its record.
func TestSessionOverSettlesOnlyCommandsThatEnded(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "before")
	checkpoint(t, s, wd, "before the commands")
	s.Keep(wd, s.Mark(t.Context(), wd), "sess-1", "call-gone")
	s.Keep(wd, s.Mark(t.Context(), wd), "sess-1", "call-live")
	made := filepath.Join(wd, "made.txt")
	put(t, made, "made")
	s.Forgo("sess-1", func(call string) bool { return call == "call-live" })
	if !recorded(s, wd, made) {
		t.Fatal("made.txt is not recorded for the command that ended")
	}
	if left := s.records(); len(left) != 1 || left[0].Call != "call-live" {
		t.Fatalf("records left = %v, want only call-live", left)
	}
}

// TestDamagedRecordsAreNeverActedOnAndGoWithAge writes records of background commands that Keep never writes: one whose mark is the
// marks folder itself, one whose tree git would read as an option, and one that is no record at all. It checks that none is returned,
// that discarding a baseline naming the marks folder removes nothing, and that cleanup removes such a file once it is older than a
// record is kept and leaves a newer one.
func TestDamagedRecordsAreNeverActedOnAndGoWithAge(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "before")
	sha := checkpoint(t, s, wd, "before the command")
	baseline := s.Mark(t.Context(), wd)
	if baseline.Tree == "" {
		t.Fatal("Mark returned no tree")
	}
	dir := filepath.Join(s.store(), keptDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"marks.json":   `{"dir": ` + strconv.Quote(wd) + `, "baseline": {"tree": "` + sha + `", "mark": "."}, "session": "s", "call": "c", "at": 1}`,
		"option.json":  `{"dir": ` + strconv.Quote(wd) + `, "baseline": {"tree": "--index-output=x"}, "session": "s", "call": "c", "at": 1}`,
		"garbage.json": "not a record",
	}
	for name, text := range files {
		put(t, filepath.Join(dir, name), text)
	}
	if got := s.records(); len(got) != 0 {
		t.Fatalf("records = %+v, want none of the damaged ones", got)
	}
	s.Discard(Baseline{Tree: "a", Mark: "."})
	marksLeft(t, s, 1)
	if changed := s.changedFrom(wd, Baseline{Tree: "--index-output=x"}); changed != nil {
		t.Fatalf("changedFrom = %q for a tree that is no object name, want nothing", changed)
	}
	old := time.Now().Add(-2 * markAge)
	if err := os.Chtimes(filepath.Join(dir, "garbage.json"), old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prune(PruneOptions{}); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "garbage.json")); err == nil {
		t.Fatal("the old damaged record is still there after cleanup")
	}
	for _, name := range []string{"marks.json", "option.json"} {
		if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s, a damaged record newer than a day, is gone after cleanup: %v", name, err)
		}
	}
	// The mark of a command still running is untouched by all of it.
	marksLeft(t, s, 1)
	s.Discard(baseline)
}

func TestKeepRecordsAtOnceAgainstABaselineWithNoMark(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "one")
	sha := checkpoint(t, s, wd, "first")

	made := filepath.Join(wd, "made.txt")
	put(t, made, "made")
	s.Keep(wd, Baseline{Tree: sha}, "sess-1", "call-1")
	if left := s.records(); len(left) != 0 {
		t.Fatalf("records = %+v, want none", left)
	}
	if !recorded(s, wd, made) {
		t.Fatal("made.txt was not recorded immediately against snapshot baseline")
	}
	if entries, err := os.ReadDir(filepath.Join(s.store(), keptDir)); err == nil && len(entries) != 0 {
		t.Fatalf("kept dir holds unexpected entries: %v", entries)
	}

	// Keeping a real mark with an empty call ID records immediately and cleans up its mark folder.
	s.Keep(wd, s.Mark(t.Context(), wd), "sess-1", "")
	if left := s.records(); len(left) != 0 {
		t.Fatalf("records after empty-call Keep = %+v, want none", left)
	}
	marksLeft(t, s, 0)
}

func TestUnfinishedRecordFilesGoWithAge(t *testing.T) {
	s, wd := fresh(t)
	put(t, filepath.Join(wd, "a.txt"), "one")
	checkpoint(t, s, wd, "first")

	dir := filepath.Join(s.store(), keptDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldTmp := filepath.Join(dir, ".abc.json.123.tmp")
	newTmp := filepath.Join(dir, ".def.json.456.tmp")
	put(t, oldTmp, "partial")
	put(t, newTmp, "partial")
	twoDaysAgo := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(oldTmp, twoDaysAgo, twoDaysAgo); err != nil {
		t.Fatal(err)
	}

	if _, err := s.Prune(PruneOptions{}); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if _, err := os.Lstat(oldTmp); !os.IsNotExist(err) {
		t.Fatalf("old unfinished record temp file still exists: %v", err)
	}
	if _, err := os.Lstat(newTmp); err != nil {
		t.Fatalf("fresh unfinished record temp file was removed: %v", err)
	}
}
