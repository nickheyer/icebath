package sqlitex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// capturedManifest is the part of a capture manifest the tests read, with identities as [dev, ino] pairs
type capturedManifest struct {
	Trigger string `json:"trigger"`
	Version int    `json:"version"`
	Go      string `json:"go"`
	PID     int    `json:"pid"`
	SQLite  string `json:"sqlite"`
	WAL     struct {
		Identity [2]uint64 `json:"identity"`
		File     string    `json:"file"`
		Bytes    int64     `json:"bytes"`
		SHA256   string    `json:"sha256"`
	} `json:"wal"`
	Main struct {
		Mode   string `json:"mode"`
		File   string `json:"file"`
		Bytes  int64  `json:"bytes"`
		Size   int64  `json:"size"`
		Header struct {
			Valid bool `json:"valid"`
		} `json:"header"`
	} `json:"main"`
	AtPath map[string][2]uint64 `json:"path_generation_at_capture"`
}

// retiredLog makes a database at path that runs a write-ahead log, moves its history into the database file, and then commits the row 42,
// which lives only in the log. It returns the release of the connection, which keeps the log open, and the log identities recorded
// before any loss
func retiredLog(t *testing.T, path string) (func(), map[string]Identity) {
	t.Helper()
	ctx := context.Background()
	conn, release := walDatabase(t, path)
	var limit, busy, logged, moved int
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_autocheckpoint=0").Scan(&limit); err != nil {
		release()
		t.Fatalf("Turning the automatic checkpoint off failed: %v", err)
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &logged, &moved); err != nil {
		release()
		t.Fatalf("The checkpoint failed: %v", err)
	}
	walExec(t, conn, "INSERT INTO rows VALUES (42)")
	ids := SidecarIdentities(path)
	if _, ok := ids["-wal"]; !ok {
		release()
		t.Fatalf("SidecarIdentities found no log beside %s after a write, and the log was expected", path)
	}
	return release, ids
}

// loseLogs removes the log and the shared memory of the database at path while a connection still holds them open
func loseLogs(t *testing.T, path string) {
	t.Helper()
	for _, suffix := range logSidecars {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("Removing %s failed: %v", path+suffix, err)
		}
	}
}

// readManifest reads the manifest of the capture folder
func readManifest(t *testing.T, folder string) capturedManifest {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(folder, RetiredManifest))
	if err != nil {
		t.Fatalf("The manifest of %s can't be read: %v", folder, err)
	}
	var manifest capturedManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("The manifest of %s is not JSON: %v", folder, err)
	}
	return manifest
}

// countRecovered copies the captured database and log of the folder into a new folder, alone, and returns how many rows hold n and how
// many rows there are in all, read through SQLite
func countRecovered(t *testing.T, folder, name string, withLog bool, n int) (int, int) {
	t.Helper()
	into := t.TempDir()
	files := []string{name}
	if withLog {
		files = append(files, name+"-wal")
	}
	for _, file := range files {
		raw, err := os.ReadFile(filepath.Join(folder, file))
		if err != nil {
			t.Fatalf("The captured file %s can't be read: %v", file, err)
		}
		if err := os.WriteFile(filepath.Join(into, file), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	conn, release := walConnect(t, filepath.Join(into, name), "_pragma=busy_timeout(0)")
	defer release()
	var found, all int
	if err := conn.QueryRowContext(context.Background(), "SELECT COUNT(*) FILTER (WHERE n = ?), COUNT(*) FROM rows", n).Scan(&found,
		&all); err != nil {
		t.Fatalf("The recovered database can't be read: %v", err)
	}
	return found, all
}

func TestCaptureRetiredKeepsTheExactGeneration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	release, ids := retiredLog(t, path)
	defer release()
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	if runtime.GOOS == "windows" {
		// Windows refuses to remove a log SQLite holds open and lists no descriptors, so it has no retired generation and the capture
		// finds no descriptor to copy from
		if _, err := CaptureRetired(&p, path, ids, "halt"); !errors.As(err, new(*CaptureError)) {
			t.Fatalf("CaptureRetired returned %v on Windows, and a *CaptureError was expected", err)
		}
		return
	}
	held, ok := captureDescriptor(ids["-wal"])
	if !ok {
		t.Fatalf("This process has no descriptor on the log %v of %s", ids["-wal"], path)
	}
	_, size, err := sidecarStat(held)
	if err != nil {
		t.Fatal(err)
	}
	original := make([]byte, size)
	if n, err := sidecarRead(held, original, 0); err != nil || int64(n) != size {
		t.Fatalf("Reading the held log gave %d of %d bytes and the error %v", n, size, err)
	}
	loseLogs(t, path)
	// A newer log at the same path belongs to a newer generation, and the capture must leave it alone
	if err := os.WriteFile(path+"-wal", []byte("a newer generation"), 0o600); err != nil {
		t.Fatal(err)
	}
	newer, _ := IdentityAt(path + "-wal")
	folder, err := CaptureRetired(&p, path, ids, "halt")
	if err != nil {
		t.Fatalf("CaptureRetired failed: %v", err)
	}
	if filepath.Dir(folder) != dir || !strings.HasPrefix(filepath.Base(folder), "state.db"+RetiredSuffix) {
		t.Errorf("CaptureRetired made %s, and a folder named state.db%s... beside the database was expected", folder, RetiredSuffix)
	}
	if staging := folder + capturePartial; walExists(staging) {
		t.Errorf("The staging folder %s is still there after the capture", staging)
	}
	captured, err := os.ReadFile(filepath.Join(folder, "state.db-wal"))
	if err != nil || !bytes.Equal(captured, original) || len(captured) == 0 {
		t.Fatalf("The captured log has %d bytes with the error %v, and the %d bytes of the held log were expected", len(captured), err,
			len(original))
	}
	manifest := readManifest(t, folder)
	sum := sha256.Sum256(captured)
	wal := ids["-wal"]
	switch {
	case manifest.Trigger != "halt", manifest.Version != RetiredVersion, manifest.PID != os.Getpid(), manifest.Go != runtime.Version(),
		manifest.SQLite == "":
		t.Errorf("The manifest records %+v", manifest)
	case manifest.WAL.Identity != [2]uint64{wal.Dev, wal.Ino}, manifest.WAL.File != "state.db-wal",
		manifest.WAL.Bytes != int64(len(captured)), manifest.WAL.SHA256 != hex.EncodeToString(sum[:]):
		t.Errorf("The manifest records the log as %+v, and the identity %v with %d bytes and the digest of the copy were expected",
			manifest.WAL, wal, len(captured))
	case manifest.AtPath["-wal"] != [2]uint64{newer.Dev, newer.Ino}:
		t.Errorf("The manifest records %v as the log at the path, and the newer log %v was expected", manifest.AtPath, newer)
	}
	info, err := os.Stat(filepath.Join(folder, "state.db"))
	if err != nil || manifest.Main.Mode != "copied" || !manifest.Main.Header.Valid || manifest.Main.Bytes != info.Size() ||
		manifest.Main.Size != info.Size() {
		t.Errorf("The manifest records the database file as %+v, and a whole copy with a valid header was expected (error %v)",
			manifest.Main, err)
	}
	if found, all := countRecovered(t, folder, "state.db", false, 42); found != 0 || all != 1 {
		t.Errorf("The captured database file alone holds %d rows with 42 among %d, and the row 42 was expected only in the log", found, all)
	}
	if found, all := countRecovered(t, folder, "state.db", true, 42); found != 1 || all != 2 {
		t.Errorf("The captured database with its log holds %d rows with 42 among %d, and 1 among 2 were expected", found, all)
	}
	if body, err := os.ReadFile(path + "-wal"); err != nil || string(body) != "a newer generation" {
		t.Errorf("The newer log at the path reads %q with the error %v after the capture, and it was expected unchanged", body, err)
	}
}

func TestCaptureRetiredRefusesToGuess(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	release, _ := retiredLog(t, path)
	defer release()
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	for name, tc := range map[string]struct {
		sidecars map[string]Identity
		says     string
	}{
		"no recorded log":         {map[string]Identity{}, "pathname"},
		"a zero identity":         {map[string]Identity{"-wal": {}}, "pathname"},
		"a log this process lost": {map[string]Identity{"-wal": {Dev: 1, Ino: 1}}, "no longer holds"},
	} {
		folder, err := CaptureRetired(&p, path, tc.sidecars, "test")
		var failed *CaptureError
		if !errors.As(err, &failed) || failed.Path != path || !strings.Contains(err.Error(), tc.says) || folder != "" {
			t.Errorf("CaptureRetired returned %q and %v for %s, and a *CaptureError for %s saying %q was expected", folder, err, name,
				path, tc.says)
		}
	}
	if made, _ := filepath.Glob(filepath.Join(dir, "state.db"+RetiredSuffix+"*")); len(made) != 0 {
		t.Errorf("A refused capture left %v", made)
	}
}

func TestCaptureCopyRemovesAShortCopy(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "state.db-wal")
	half := func(off int64, n int) ([]byte, error) {
		if off >= 5 {
			return nil, nil
		}
		return bytes.Repeat([]byte{7}, min(n, 5)), nil
	}
	_, err := captureCopy(filepath.Join(dir, "state.db"), half, dest, 10)
	var failed *CaptureError
	if !errors.As(err, &failed) || !strings.Contains(err.Error(), "Only 5 of the 10 bytes") {
		t.Fatalf("captureCopy returned %v for a read that ended at 5 of 10 bytes, and a *CaptureError was expected", err)
	}
	for _, left := range []string{dest, dest + capturePart} {
		if walExists(left) {
			t.Errorf("A short copy left %s", left)
		}
	}
	whole := func(off int64, n int) ([]byte, error) { return bytes.Repeat([]byte{9}, n), nil }
	copied, err := captureCopy(filepath.Join(dir, "state.db"), whole, dest, 10)
	sum := sha256.Sum256(bytes.Repeat([]byte{9}, 10))
	if err != nil || copied.Bytes != 10 || copied.File != "state.db-wal" || copied.SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("captureCopy returned %+v and %v for a whole read, and 10 bytes with their digest were expected", copied, err)
	}
	if walExists(dest + capturePart) {
		t.Errorf("A whole copy left its part file %s", dest+capturePart)
	}
}

func TestCaptureMainKeepsTheHeaderAboveTheLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.db")
	header := builtHeader(4096, 3, 9, 0, 77, 3)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(header)
	if err == nil {
		// The file grows past the limit without writing its bytes: the system keeps the rest as a hole
		err = f.Truncate(RetiredImageMax + 1)
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(dir, "staging")
	if err := os.Mkdir(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	var p Prober
	t.Cleanup(func() { releaseProbes(&p) })
	main, err := captureMain(&p, path, staging)
	if err != nil {
		t.Fatalf("captureMain failed: %v", err)
	}
	if main.Mode != "header_only" || main.File != "big.db.header" || main.Bytes != HeaderSize || main.Size != RetiredImageMax+1 ||
		!main.Header.Valid || main.Header.ApplicationID != 77 || main.SHA256 != "" {
		t.Errorf("captureMain recorded %+v for a file past the limit, and its header alone was expected", main)
	}
	if kept, err := os.ReadFile(filepath.Join(staging, "big.db.header")); err != nil || !bytes.Equal(kept, header) {
		t.Errorf("The kept header reads %d bytes with the error %v, and the 100 header bytes were expected", len(kept), err)
	}
	if walExists(filepath.Join(staging, "big.db")) {
		t.Error("captureMain copied a file past the limit whole")
	}
}

func TestCaptureFolderNumbersATakenName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	at := time.Date(2026, 12, 8, 9, 30, 5, 0, time.FixedZone("east", 3*3600))
	first := captureFolder(path, at)
	want := filepath.Join(dir, "state.db"+RetiredSuffix+"20261208-063005-"+strconv.Itoa(os.Getpid()))
	if first != want {
		t.Fatalf("captureFolder returned %s, and %s with the time in UTC was expected", first, want)
	}
	if err := os.Mkdir(first, 0o700); err != nil {
		t.Fatal(err)
	}
	if second := captureFolder(path, at); second != want+"-1" {
		t.Errorf("captureFolder returned %s while %s is taken, and %s-1 was expected", second, first, want)
	}
	if err := os.Mkdir(want+"-1"+capturePartial, 0o700); err != nil {
		t.Fatal(err)
	}
	if third := captureFolder(path, at); third != want+"-2" {
		t.Errorf("captureFolder returned %s while %s-1 is being filled, and %s-2 was expected", third, want, want)
	}
}
