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
		{"old idle init-adopted server", 1, 2 * least, true, []string{"LISTEN", "CLOSE_WAIT"}, true},
		{"old server with parent pid 0", 0, least, true, nil, true},
		{"server with live parent", 4242, 2 * least, true, nil, false},
		{"server younger than minimum age", 1, least - time.Second, true, nil, false},
		{"unidentified non-server process", 1, 2 * least, false, nil, false},
		{"server with active connection", 1, 2 * least, true, []string{"LISTEN", "ESTABLISHED"}, false},
	} {
		if got := IdleOrphan(tc.parent, tc.age, least, tc.server, tc.states); got != tc.want {
			t.Errorf("IdleOrphan(%s) = %v; expected %v", tc.name, got, tc.want)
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
		t.Errorf("ConcreteHolders = %v; expected [7 8]", got)
	}
}

func TestIdentityMarshalJSON(t *testing.T) {
	got, err := json.Marshal(map[string]any{"identity": Identity{Dev: 66306, Ino: 1 << 60}, "none": (*Identity)(nil)})
	if want := `{"identity":[66306,1152921504606846976],"none":null}`; err != nil || string(got) != want {
		t.Errorf("json.Marshal = (%s, %v); expected %s", got, err, want)
	}
}

func TestSidecarIdentitiesListsTheLogFilesThere(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	makeFile(t, path, "database", 0o600)
	if got := SidecarIdentities(path); len(got) != 0 {
		t.Errorf("SidecarIdentities without WAL = %v; expected empty", got)
	}
	makeFile(t, path+"-wal", "log", 0o600)
	got := SidecarIdentities(path)
	wal, ok := IdentityAt(path + "-wal")
	if !ok || len(got) != 1 || got["-wal"] != wal {
		t.Errorf("SidecarIdentities with WAL = %v; expected %v", got, wal)
	}
	database, _ := IdentityAt(path)
	if database == wal {
		t.Errorf("database and WAL share identity %v", wal)
	}
	if _, ok := IdentityAt(filepath.Join(dir, "missing.db")); ok {
		t.Error("IdentityAt succeeded for missing file")
	}
}

func TestHeldGenerationNamesEachProcessOnce(t *testing.T) {
	err := &HeldGeneration{Path: "/data/state.db", Holders: []SidecarHolder{
		{PID: 12, Target: "/data/state.db-wal" + deletedMark},
		{PID: 12, Target: "/data/state.db-shm" + deletedMark},
		{PID: 30, Target: "/data/state.db-wal" + deletedMark},
	}}
	want := "PIDs 12, 30 still have an earlier write-ahead log of /data/state.db open, though the path no longer refers to that log. " +
		"Opening a new connection would start a second log and split history, so the database was not opened. Quit those processes, then try again."
	if err.Error() != want {
		t.Errorf("HeldGeneration.Error() = %q; expected %q", err.Error(), want)
	}
}

func TestDeletedSidecarHoldersFindsNoneWhileTheLogStays(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	conn, release := walDatabase(t, path)
	defer release()
	walExec(t, conn, "INSERT INTO rows VALUES (2)")
	if holders, err := DeletedSidecarHolders(path); len(holders) != 0 || err != nil {
		t.Errorf("DeletedSidecarHolders with active WAL = (%v, %v); expected empty", holders, err)
	}
	if holders, err := OwnDeletedSidecars(path); len(holders) != 0 || err != nil {
		t.Errorf("OwnDeletedSidecars with active WAL = (%v, %v); expected empty", holders, err)
	}
	if err := RefuseDeletedGeneration(path); err != nil {
		t.Errorf("RefuseDeletedGeneration with active WAL = %v; expected nil", err)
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
			t.Errorf("CountHolders(%s) = (%d, %v); expected >= 1, true", path, n, ok)
		}
	case "windows":
		if ok && n < 1 {
			t.Errorf("CountHolders(%s) = %d; expected >= 1", path, n)
		}
	default:
		if ok {
			t.Errorf("CountHolders = (%d, true) on unsupported platform", n)
		}
	}
	missing := filepath.Join(t.TempDir(), "absent.db")
	if n, ok := CountHolders(missing); ok && n != 0 {
		t.Errorf("CountHolders(%s) = %d; expected 0", missing, n)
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
			t.Errorf("sidecarWatched[%s] = %q among %v; expected %q", want, got, watched, want)
		}
	}
	for spelling := range watched {
		if strings.Contains(spelling, deletedMark) {
			t.Errorf("sidecarWatched retained deleted marker in %s", spelling)
		}
	}
	if err := RefuseDeletedGeneration(path); err != nil {
		t.Errorf("RefuseDeletedGeneration(missing) = %v; expected nil", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("RefuseDeletedGeneration created file at %s", path)
	}
}
