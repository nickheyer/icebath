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

// capturedManifest models the subset of manifest.json verified by tests, with identities as [dev, ino] pairs.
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

// retiredLog creates a WAL database at path, checkpoints it, inserts row 42 into the uncheckpointed WAL,
// and returns a release callback along with the recorded sidecar identities.
func retiredLog(t *testing.T, path string) (func(), map[string]Identity) {
	t.Helper()
	ctx := context.Background()
	conn, release := walDatabase(t, path)
	var limit, busy, logged, moved int
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_autocheckpoint=0").Scan(&limit); err != nil {
		release()
		t.Fatalf("failed to disable wal_autocheckpoint: %v", err)
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &logged, &moved); err != nil {
		release()
		t.Fatalf("checkpoint failed: %v", err)
	}
	walExec(t, conn, "INSERT INTO rows VALUES (42)")
	ids := SidecarIdentities(path)
	if _, ok := ids["-wal"]; !ok {
		release()
		t.Fatalf("SidecarIdentities missed -wal beside %s after write", path)
	}
	return release, ids
}

// loseLogs removes the WAL and SHM files at path while a connection still has them open.
func loseLogs(t *testing.T, path string) {
	t.Helper()
	for _, suffix := range logSidecars {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("removing %s failed: %v", path+suffix, err)
		}
	}
}

// readManifest parses manifest.json from folder.
func readManifest(t *testing.T, folder string) capturedManifest {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(folder, RetiredManifest))
	if err != nil {
		t.Fatalf("failed to read manifest in %s: %v", folder, err)
	}
	var manifest capturedManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("invalid manifest JSON in %s: %v", folder, err)
	}
	return manifest
}

// countRecovered copies the captured database (and optionally WAL) from folder to an isolated directory and counts matching rows and total rows.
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
			t.Fatalf("failed to read captured file %s: %v", file, err)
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
		t.Fatalf("failed to query recovered database: %v", err)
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
		// Windows blocks unlinking an open WAL and does not list open descriptors, so captureDescriptor finds no descriptor.
		if _, err := CaptureRetired(&p, path, ids, "halt"); !errors.As(err, new(*CaptureError)) {
			t.Fatalf("CaptureRetired returned %v on Windows; expected *CaptureError", err)
		}
		return
	}
	held, ok := captureDescriptor(ids["-wal"])
	if !ok {
		t.Fatalf("no open descriptor found for WAL %v of %s", ids["-wal"], path)
	}
	_, size, err := sidecarStat(held)
	if err != nil {
		t.Fatal(err)
	}
	original := make([]byte, size)
	if n, err := sidecarRead(held, original, 0); err != nil || int64(n) != size {
		t.Fatalf("reading open WAL returned %d/%d bytes, err=%v", n, size, err)
	}
	loseLogs(t, path)
	// A newer WAL at the same path belongs to a newer generation; CaptureRetired must leave it untouched.
	if err := os.WriteFile(path+"-wal", []byte("a newer generation"), 0o600); err != nil {
		t.Fatal(err)
	}
	newer, _ := IdentityAt(path + "-wal")
	folder, err := CaptureRetired(&p, path, ids, "halt")
	if err != nil {
		t.Fatalf("CaptureRetired failed: %v", err)
	}
	if filepath.Dir(folder) != dir || !strings.HasPrefix(filepath.Base(folder), "state.db"+RetiredSuffix) {
		t.Errorf("CaptureRetired created %s; expected state.db%s... beside database", folder, RetiredSuffix)
	}
	if staging := folder + capturePartial; walExists(staging) {
		t.Errorf("staging directory %s remained after capture", staging)
	}
	captured, err := os.ReadFile(filepath.Join(folder, "state.db-wal"))
	if err != nil || !bytes.Equal(captured, original) || len(captured) == 0 {
		t.Fatalf("captured WAL has %d bytes (err=%v); expected %d bytes", len(captured), err, len(original))
	}
	manifest := readManifest(t, folder)
	sum := sha256.Sum256(captured)
	wal := ids["-wal"]
	switch {
	case manifest.Trigger != "halt", manifest.Version != RetiredVersion, manifest.PID != os.Getpid(), manifest.Go != runtime.Version(),
		manifest.SQLite == "":
		t.Errorf("unexpected manifest fields: %+v", manifest)
	case manifest.WAL.Identity != [2]uint64{wal.Dev, wal.Ino}, manifest.WAL.File != "state.db-wal",
		manifest.WAL.Bytes != int64(len(captured)), manifest.WAL.SHA256 != hex.EncodeToString(sum[:]):
		t.Errorf("manifest WAL = %+v; expected identity %v, %d bytes, digest %s", manifest.WAL, wal, len(captured), hex.EncodeToString(sum[:]))
	case manifest.AtPath["-wal"] != [2]uint64{newer.Dev, newer.Ino}:
		t.Errorf("manifest AtPath = %v; expected newer WAL %v", manifest.AtPath, newer)
	}
	info, err := os.Stat(filepath.Join(folder, "state.db"))
	if err != nil || manifest.Main.Mode != "copied" || !manifest.Main.Header.Valid || manifest.Main.Bytes != info.Size() ||
		manifest.Main.Size != info.Size() {
		t.Errorf("manifest Main = %+v (stat err=%v); expected full copy with valid header", manifest.Main, err)
	}
	if found, all := countRecovered(t, folder, "state.db", false, 42); found != 0 || all != 1 {
		t.Errorf("captured main file alone has %d rows with n=42 out of %d; expected 0 of 1", found, all)
	}
	if found, all := countRecovered(t, folder, "state.db", true, 42); found != 1 || all != 2 {
		t.Errorf("captured database with WAL has %d rows with n=42 out of %d; expected 1 of 2", found, all)
	}
	if body, err := os.ReadFile(path + "-wal"); err != nil || string(body) != "a newer generation" {
		t.Errorf("newer WAL at path changed to %q (err=%v); expected unchanged", body, err)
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
		contains string
	}{
		"no recorded log":      {map[string]Identity{}, "pathname"},
		"zero identity":        {map[string]Identity{"-wal": {}}, "pathname"},
		"lost open descriptor": {map[string]Identity{"-wal": {Dev: 1, Ino: 1}}, "no longer has an open descriptor"},
	} {
		folder, err := CaptureRetired(&p, path, tc.sidecars, "test")
		var failed *CaptureError
		if !errors.As(err, &failed) || failed.Path != path || !strings.Contains(err.Error(), tc.contains) || folder != "" {
			t.Errorf("CaptureRetired(%s) = (%q, %v); expected *CaptureError for %s containing %q", name, folder, err, path, tc.contains)
		}
	}
	if made, _ := filepath.Glob(filepath.Join(dir, "state.db"+RetiredSuffix+"*")); len(made) != 0 {
		t.Errorf("refused capture left directories: %v", made)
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
	if !errors.As(err, &failed) || !strings.Contains(err.Error(), "Read only 5 of 10 bytes") {
		t.Fatalf("captureCopy returned %v for 5/10 bytes; expected *CaptureError", err)
	}
	for _, left := range []string{dest, dest + capturePart} {
		if walExists(left) {
			t.Errorf("short copy left %s", left)
		}
	}
	whole := func(off int64, n int) ([]byte, error) { return bytes.Repeat([]byte{9}, n), nil }
	copied, err := captureCopy(filepath.Join(dir, "state.db"), whole, dest, 10)
	sum := sha256.Sum256(bytes.Repeat([]byte{9}, 10))
	if err != nil || copied.Bytes != 10 || copied.File != "state.db-wal" || copied.SHA256 != hex.EncodeToString(sum[:]) {
		t.Errorf("captureCopy = (%+v, %v); expected 10 bytes with digest", copied, err)
	}
	if walExists(dest + capturePart) {
		t.Errorf("complete copy left temporary file %s", dest+capturePart)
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
		// Extend the file past RetiredImageMax as a sparse file.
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
		t.Errorf("captureMain = %+v for oversized file; expected header_only", main)
	}
	if kept, err := os.ReadFile(filepath.Join(staging, "big.db.header")); err != nil || !bytes.Equal(kept, header) {
		t.Errorf("captured header has %d bytes (err=%v); expected 100-byte header", len(kept), err)
	}
	if walExists(filepath.Join(staging, "big.db")) {
		t.Error("captureMain copied oversized file in full")
	}
}

func TestCaptureFolderNumbersATakenName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	at := time.Date(2026, 12, 8, 9, 30, 5, 0, time.FixedZone("east", 3*3600))
	first := captureFolder(path, at)
	want := filepath.Join(dir, "state.db"+RetiredSuffix+"20261208-063005-"+strconv.Itoa(os.Getpid()))
	if first != want {
		t.Fatalf("captureFolder = %s; expected UTC timestamped path %s", first, want)
	}
	if err := os.Mkdir(first, 0o700); err != nil {
		t.Fatal(err)
	}
	if second := captureFolder(path, at); second != want+"-1" {
		t.Errorf("captureFolder = %s when %s exists; expected %s-1", second, first, want)
	}
	if err := os.Mkdir(want+"-1"+capturePartial, 0o700); err != nil {
		t.Fatal(err)
	}
	if third := captureFolder(path, at); third != want+"-2" {
		t.Errorf("captureFolder = %s when %s-1 is in progress; expected %s-2", third, want, want)
	}
}
