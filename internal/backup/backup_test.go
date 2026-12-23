package backup

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Verify sweepLeft deletes staging files from dead processes or the current process
// while preserving files from live processes and unrelated user files.
func TestWhatACutBackupLeftIsSwept(t *testing.T) {
	// Use MaxInt32 as a guaranteed non-existent PID.
	none := 1<<31 - 1
	if !proc.Gone(none) {
		t.Fatalf("unexpected active process with pid %d", none)
	}
	gone, mine, runs := strconv.Itoa(none), strconv.Itoa(os.Getpid()), strconv.Itoa(os.Getppid())
	cases := []struct {
		name  string
		names []*regexp.Regexp
		// Expected removed (goes) and preserved (stays) entries.
		goes, stays []string
	}{
		{"custom archive directory", []*regexp.Regexp{archiveName(), stageName()},
			[]string{".icebath-backup-" + gone + "-icebath-20261201-101500.zip.partial", ".icebath-backup-" + gone + "-stage-4821",
				".icebath-backup-" + mine + "-mine.zip.partial", ".icebath-backup-" + mine + "-stage-77"},
			[]string{".icebath-backup-" + runs + "-theirs.zip.partial", ".icebath-backup-" + runs + "-stage-9", "icebath-20261201-101500.zip",
				".notes." + gone + ".partial", ".backup-stage-" + gone + "-12", ".icebath-backup-" + gone + "-stage-", ".icebath-backup-x-a.partial",
				".download." + gone + "-55.restore"}},
		{"snapshots directory", []*regexp.Regexp{partialName()},
			[]string{".20261201-101500." + gone + ".partial", ".20261201-101500-before-update." + mine + ".partial"},
			[]string{".20261201-101500." + runs + ".partial", "20261201-101500", ".20261201-101500.partial", ".icebath-backup-" + gone + "-stage-3"}},
		{"restore target directory", []*regexp.Regexp{stagedName()},
			[]string{".sessions.db." + gone + "-1234.restore", ".sessions.db." + gone + "-1234.restore-wal", ".sessions.db." + gone + "-1234.restore-shm",
				".sessions.db." + gone + "-1234.restore-journal", ".config.yaml." + mine + "-9.restore"},
			[]string{".sessions.db." + runs + "-1234.restore", "sessions.db", "sessions.db-wal", ".sessions.db." + gone + ".restore",
				".sessions.db." + gone + "-1234.restore-old", ".20261201-101500." + gone + ".partial"}},
	}
	for _, c := range cases {
		dir := t.TempDir()
		for i, name := range slices.Concat(c.goes, c.stays) {
			path := filepath.Join(dir, name)
			var err error
			// Alternate between directories and files to cover both database staging directories and partial files.
			if i%2 == 1 {
				if err = os.Mkdir(path, 0o700); err == nil {
					err = os.WriteFile(filepath.Join(path, "copy.db"), []byte("x"), 0o600)
				}
			} else {
				err = os.WriteFile(path, []byte("x"), 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		sweepLeft(dir, c.names...)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var left []string
		for _, entry := range entries {
			left = append(left, entry.Name())
		}
		for _, name := range c.goes {
			if slices.Contains(left, name) {
				t.Errorf("%s: expected %s to be removed", c.name, name)
			}
		}
		for _, name := range c.stays {
			if !slices.Contains(left, name) {
				t.Errorf("%s: expected %s to be preserved", c.name, name)
			}
		}
	}
}
