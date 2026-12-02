package backup

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"testing"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// What a backup or a restore cut short left in a folder goes by the names it wrote for a moment: of a process that no longer runs, and of
// this one, which holds the lock and has begun writing nothing. What a process that still runs writes stays, and so does everything
// another program keeps in a folder a person chose for an archive, whatever it is named
func TestWhatACutBackupLeftIsSwept(t *testing.T) {
	// A pid no process has, found as the sweep asks: the highest a signed 32 bit number holds, which no system here gives out
	none := 1<<31 - 1
	if !proc.Gone(none) {
		t.Fatalf("a process runs with the pid %d", none)
	}
	gone, mine, runs := strconv.Itoa(none), strconv.Itoa(os.Getpid()), strconv.Itoa(os.Getppid())
	cases := []struct {
		name  string
		names []*regexp.Regexp
		// Entries by whether the sweep takes them
		goes, stays []string
	}{
		{"the folder a person chose for an archive", []*regexp.Regexp{archiveName, stageName},
			[]string{".icebath-backup-" + gone + "-icebath-20261201-101500.zip.partial", ".icebath-backup-" + gone + "-stage-4821",
				".icebath-backup-" + mine + "-mine.zip.partial", ".icebath-backup-" + mine + "-stage-77"},
			[]string{".icebath-backup-" + runs + "-theirs.zip.partial", ".icebath-backup-" + runs + "-stage-9", "icebath-20261201-101500.zip",
				".notes." + gone + ".partial", ".backup-stage-" + gone + "-12", ".icebath-backup-" + gone + "-stage-", ".icebath-backup-x-a.partial",
				".download." + gone + "-55.restore"}},
		{"the folder of the snapshots", []*regexp.Regexp{partialName},
			[]string{".20261201-101500." + gone + ".partial", ".20261201-101500-before-update." + mine + ".partial"},
			[]string{".20261201-101500." + runs + ".partial", "20261201-101500", ".20261201-101500.partial", ".icebath-backup-" + gone + "-stage-3"}},
		{"a folder a restore writes into", []*regexp.Regexp{stagedName},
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
			// A folder with something in it every other time, as the copies of the databases an archive takes are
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
				t.Errorf("%s: %s was left", c.name, name)
			}
		}
		for _, name := range c.stays {
			if !slices.Contains(left, name) {
				t.Errorf("%s: %s was taken", c.name, name)
			}
		}
	}
}
