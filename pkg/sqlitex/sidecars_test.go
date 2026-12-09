package sqlitex

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestIdleOrphanNeedsEveryFact(t *testing.T) {
	const least = time.Minute
	for _, tc := range []struct {
		name   string
		parent int
		age    time.Duration
		server bool
		states []string
		want   bool
	}{
		{"an old idle server adopted by init", 1, 2 * least, true, []string{"LISTEN", "CLOSE_WAIT"}, true},
		{"an old server whose parent is pid 0", 0, least, true, nil, true},
		{"a server with a live parent", 4242, 2 * least, true, nil, false},
		{"a server younger than the least age", 1, least - time.Second, true, nil, false},
		{"a process the caller did not identify", 1, 2 * least, false, nil, false},
		{"a server with a client connected", 1, 2 * least, true, []string{"LISTEN", "ESTABLISHED"}, false},
	} {
		if got := IdleOrphan(tc.parent, tc.age, least, tc.server, tc.states); got != tc.want {
			t.Errorf("IdleOrphan returned %v for %s, and %v was expected", got, tc.name, tc.want)
		}
	}
}

func TestConcreteHoldersKeepsProvenHoldersOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	holders := []SidecarHolder{
		{PID: 7, Target: path + "-wal" + deletedMark},
		{PID: -1, Target: path},
		{PID: 0, Target: path},
		{PID: 9, Target: filepath.Join(dir, "other.db")},
		{PID: 8, Target: strings.Join([]string{dir, "sub", "..", "state.db"}, string(filepath.Separator))},
		{PID: 7, Target: path + "-shm"},
		{PID: 5, Target: path + "-journal"},
	}
	if got := ConcreteHolders(path, holders); !slices.Equal(got, []int{7, 8}) {
		t.Errorf("ConcreteHolders returned %v, and [7 8] was expected", got)
	}
}

func TestIdentityMarshalJSON(t *testing.T) {
	got, err := json.Marshal(map[string]any{"identity": Identity{Dev: 66306, Ino: 1 << 60}, "none": (*Identity)(nil)})
	if want := `{"identity":[66306,1152921504606846976],"none":null}`; err != nil || string(got) != want {
		t.Errorf("json.Marshal wrote %s with the error %v, and %s was expected", got, err, want)
	}
}

func TestSidecarIdentitiesListsTheLogFilesThere(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	makeFile(t, path, "database", 0o600)
	if got := SidecarIdentities(path); len(got) != 0 {
		t.Errorf("SidecarIdentities returned %v with no log beside the database, and nothing was expected", got)
	}
	makeFile(t, path+"-wal", "log", 0o600)
	got := SidecarIdentities(path)
	wal, ok := IdentityAt(path + "-wal")
	if !ok || len(got) != 1 || got["-wal"] != wal {
		t.Errorf("SidecarIdentities returned %v with only the log there, and the log's identity %v was expected", got, wal)
	}
	database, _ := IdentityAt(path)
	if database == wal {
		t.Errorf("The database and its log share the identity %v", wal)
	}
	if _, ok := IdentityAt(filepath.Join(dir, "missing.db")); ok {
		t.Error("IdentityAt gave an identity for a missing file")
	}
}

func TestHeldGenerationNamesEachProcessOnce(t *testing.T) {
	err := &HeldGeneration{Path: "/data/state.db", Holders: []SidecarHolder{
		{PID: 12, Target: "/data/state.db-wal" + deletedMark},
		{PID: 12, Target: "/data/state.db-shm" + deletedMark},
		{PID: 30, Target: "/data/state.db-wal" + deletedMark},
	}}
	want := "The processes 12, 30 keep an earlier write-ahead log of the database /data/state.db open, and the path no longer names that " +
		"log. A new connection would start a second log beside it, so the database was not opened. Quit those processes, then open it again."
	if err.Error() != want {
		t.Errorf("HeldGeneration reads %q, and %q was expected", err.Error(), want)
	}
}

func TestDeletedSidecarHoldersFindsNoneWhileTheLogStays(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	conn, release := walDatabase(t, path)
	defer release()
	walExec(t, conn, "INSERT INTO rows VALUES (2)")
	if holders, err := DeletedSidecarHolders(path); len(holders) != 0 || err != nil {
		t.Errorf("DeletedSidecarHolders returned %v and %v while the log is at its path, and neither was expected", holders, err)
	}
	if holders, err := OwnDeletedSidecars(path); len(holders) != 0 || err != nil {
		t.Errorf("OwnDeletedSidecars returned %v and %v while the log is at its path, and neither was expected", holders, err)
	}
	if err := RefuseDeletedGeneration(path); err != nil {
		t.Errorf("RefuseDeletedGeneration returned %v while the log is at its path", err)
	}
}

func TestCountHoldersSeesThisProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	_, release := walDatabase(t, path)
	defer release()
	n, ok := CountHolders(path)
	switch runtime.GOOS {
	case "linux", "darwin":
		if !ok || n < 1 {
			t.Errorf("CountHolders returned %d, %v while this process has %s open, and at least 1 was expected", n, ok, path)
		}
	case "windows":
		if ok && n < 1 {
			t.Errorf("CountHolders returned %d while this process has %s open, and at least 1 was expected", n, path)
		}
	default:
		if ok {
			t.Errorf("CountHolders returned %d, true on a system that names no open files of other processes", n)
		}
	}
	missing := filepath.Join(t.TempDir(), "absent.db")
	if n, ok := CountHolders(missing); ok && n != 0 {
		t.Errorf("CountHolders returned %d for the missing file %s", n, missing)
	}
}

func TestSidecarWatchedSpellsTheLinkedFolder(t *testing.T) {
	folder := t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if !makeLink(t, folder, alias) {
		return
	}
	path := filepath.Join(alias, "state.db")
	watched := sidecarWatched(path)
	resolved, err := filepath.EvalSymlinks(folder)
	if err != nil {
		t.Fatal(err)
	}
	spellings := []string{path + "-wal", path + "-shm", filepath.Join(resolved, "state.db-wal"), filepath.Join(resolved, "state.db-shm")}
	for _, want := range spellings {
		if got, ok := watched[want]; !ok || got != want {
			t.Errorf("sidecarWatched has %q for %s, and the path itself was expected among %v", got, want, watched)
		}
	}
	for spelling := range watched {
		if strings.Contains(spelling, deletedMark) {
			t.Errorf("sidecarWatched keeps the mark in %s", spelling)
		}
	}
	if err := RefuseDeletedGeneration(path); err != nil {
		t.Errorf("RefuseDeletedGeneration returned %v for a database that is not there", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("The scans made a file at %s", path)
	}
}
