//go:build !windows

package sqlitex

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
)

// parkedRecord returns the parked descriptor entry for info without touching its user count or recency clock.
func parkedRecord(info os.FileInfo) *parked {
	id, ok := fileIDOf(info)
	if !ok {
		return nil
	}
	safeFiles.mu.Lock()
	defer safeFiles.mu.Unlock()
	return safeFiles.byID[id]
}

// parkedCount returns the number of descriptors currently parked by OpenRegular.
func parkedCount() int {
	safeFiles.mu.Lock()
	defer safeFiles.mu.Unlock()
	return len(safeFiles.parked)
}

func TestOpenRegularRechecksAccessToParkedFiles(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { ReleaseRegular(dir) })
	path := filepath.Join(dir, "data.db")
	if err := os.WriteFile(path, sqliteMagic, 0o600); err != nil {
		t.Fatal(err)
	}
	f, info, err := OpenRegular(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil || parkedRecord(info) == nil {
		t.Fatalf("expected a parked descriptor after closing, got %v", err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	if checkReadAccess(path) == nil {
		t.Skip("this account can read files with mode 000")
	}
	if f, _, err := OpenRegular(path); !errors.Is(err, os.ErrPermission) {
		f.Close()
		t.Fatalf("reopening an unreadable file returned %v", err)
	}
}

func TestOpenRegularReleasesUnlinkedSidecar(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { ReleaseRegular(dir) })
	wal := filepath.Join(dir, "x.db-wal")
	if err := os.WriteFile(wal, []byte("wal content"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, info, err := OpenRegular(wal)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	kept := parkedRecord(info)
	if kept == nil {
		t.Fatal("expected sidecar descriptor to stay parked after close")
	}
	fd := kept.fd
	id, ok := fileIDOf(info)
	if !ok {
		t.Fatal("fileIDOf failed for regular file")
	}
	if err := os.Remove(wal); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other.txt")
	if err := os.WriteFile(other, []byte("plain"), 0o600); err != nil {
		t.Fatal(err)
	}
	o, _, err := OpenRegular(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	if parkedRecord(info) != nil {
		t.Fatal("unlinked sidecar remained parked after next OpenRegular")
	}
	if isSafeOpenFD(fd) {
		t.Fatalf("released fd %d still tracked in safeFiles", fd)
	}
	if own, listed := OwnDescriptors(); listed {
		for _, d := range own {
			if d.Dev == id.dev && d.Ino == id.ino {
				t.Fatalf("unlinked sidecar inode still open on fd %d", d.FD)
			}
		}
	}
	if runtime.GOOS == "linux" {
		if target, err := os.Readlink(filepath.Join("/proc/self/fd", strconv.Itoa(fd))); err == nil &&
			filepath.Clean(target) == wal+" (deleted)" {
			t.Fatalf("/proc/self/fd/%d still points to deleted %s", fd, wal)
		}
	}
}

func TestOpenRegularKeepsUnlinkedFileWhileHeldElsewhere(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { ReleaseRegular(dir) })
	wal := filepath.Join(dir, "held.db-wal")
	if err := os.WriteFile(wal, []byte("wal bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	holder, err := os.Open(wal)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()

	f, info, err := OpenRegular(wal)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(wal); err != nil {
		t.Fatal(err)
	}
	trigger := filepath.Join(dir, "trigger.txt")
	if err := os.WriteFile(trigger, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	openAndClose := func() {
		t.Helper()
		rf, _, err := OpenRegular(trigger)
		if err != nil {
			t.Fatal(err)
		}
		if err := rf.Close(); err != nil {
			t.Fatal(err)
		}
	}
	openAndClose()
	if parkedRecord(info) == nil {
		t.Fatal("unlinked file was released while another descriptor in this process still held it")
	}
	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
	openAndClose()
	if parkedRecord(info) != nil {
		t.Fatal("unlinked file stayed parked after the last external descriptor closed")
	}
}

func TestOpenRegularPlainVsSQLiteParking(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { ReleaseRegular(dir) })

	plainPath := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(plainPath, []byte("just plain text content here"), 0o600); err != nil {
		t.Fatal(err)
	}
	holder, err := os.Open(plainPath)
	if err != nil {
		t.Fatal(err)
	}
	rf, plainInfo, err := OpenRegular(plainPath)
	if err != nil {
		holder.Close()
		t.Fatal(err)
	}
	if err := rf.Close(); err != nil {
		holder.Close()
		t.Fatal(err)
	}
	keptPlain := parkedRecord(plainInfo)
	if keptPlain == nil || !keptPlain.plain {
		holder.Close()
		t.Fatalf("expected plain text file held elsewhere to park with plain=true, got %+v", keptPlain)
	}

	dbPath := filepath.Join(dir, "real.db")
	if err := os.WriteFile(dbPath, sqliteMagic, 0o600); err != nil {
		holder.Close()
		t.Fatal(err)
	}
	dbf, dbInfo, err := OpenRegular(dbPath)
	if err != nil {
		holder.Close()
		t.Fatal(err)
	}
	if err := dbf.Close(); err != nil {
		holder.Close()
		t.Fatal(err)
	}
	if keptDB := parkedRecord(dbInfo); keptDB == nil || keptDB.plain {
		holder.Close()
		t.Fatalf("expected SQLite file to park with plain=false, got %+v", keptDB)
	}

	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "probe.txt")
	if err := os.WriteFile(other, []byte("trigger release"), 0o600); err != nil {
		t.Fatal(err)
	}
	of, _, err := OpenRegular(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := of.Close(); err != nil {
		t.Fatal(err)
	}
	if parkedRecord(plainInfo) != nil {
		t.Fatal("plain file stayed parked after the other descriptor closed")
	}
	if parkedRecord(dbInfo) == nil {
		t.Fatal("SQLite database descriptor was released while the file still existed")
	}
}

func TestOpenRegularActiveReadersSurviveReleaseAndShareDescriptor(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { ReleaseRegular(dir) })
	wal := filepath.Join(dir, "shared.db-wal")
	want := []byte("shared wal payload")
	if err := os.WriteFile(wal, want, 0o600); err != nil {
		t.Fatal(err)
	}

	r1, info, err := OpenRegular(wal)
	if err != nil {
		t.Fatal(err)
	}
	r2, _, err := OpenRegular(wal)
	if err != nil {
		r1.Close()
		t.Fatal(err)
	}
	if r1.file != r2.file {
		r1.Close()
		r2.Close()
		t.Fatal("expected two readers of the same parked file to share one descriptor")
	}
	if err := os.Remove(wal); err != nil {
		r1.Close()
		r2.Close()
		t.Fatal(err)
	}
	ReleaseRegular("")
	if parkedRecord(info) == nil {
		r1.Close()
		r2.Close()
		t.Fatal("ReleaseRegular closed a parked descriptor still held by active readers")
	}
	got1, err := io.ReadAll(r1)
	if err != nil || !bytes.Equal(got1, want) {
		r1.Close()
		r2.Close()
		t.Fatalf("first reader got %q, %v; want %q", got1, err, want)
	}
	if err := r1.Close(); err != nil {
		r2.Close()
		t.Fatal(err)
	}
	ReleaseRegular("")
	if parkedRecord(info) == nil {
		r2.Close()
		t.Fatal("closing the first reader allowed release while the second reader was still open")
	}
	got2, err := io.ReadAll(r2)
	if err != nil || !bytes.Equal(got2, want) {
		r2.Close()
		t.Fatalf("second reader got %q, %v; want %q", got2, err, want)
	}
	if err := r2.Close(); err != nil {
		t.Fatal(err)
	}
	ReleaseRegular("")
	if parkedRecord(info) != nil {
		t.Fatal("unlinked file stayed parked after all readers closed")
	}
}

func TestReleaseRegularScopesToDatabaseSidecarsAndSubtree(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { ReleaseRegular(dir) })

	db := filepath.Join(dir, "store.db")
	other := filepath.Join(dir, "other.db")
	sub := filepath.Join(dir, "tree")
	nested := filepath.Join(sub, "nested.db")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	parkFile := func(path string, content []byte) os.FileInfo {
		t.Helper()
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		f, info, err := OpenRegular(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if parkedRecord(info) == nil {
			t.Fatalf("%s was not parked", path)
		}
		return info
	}

	dbInfo := parkFile(db, sqliteMagic)
	walInfo := parkFile(db+"-wal", []byte("wal"))
	shmInfo := parkFile(db+"-shm", []byte("shm"))
	jrnInfo := parkFile(db+"-journal", []byte("journal"))
	otherInfo := parkFile(other, sqliteMagic)
	nestedInfo := parkFile(nested, sqliteMagic)

	if closed := ReleaseRegular(db); closed < 4 {
		t.Fatalf("ReleaseRegular(%s) closed %d, want at least 4", db, closed)
	}
	for name, info := range map[string]os.FileInfo{"db": dbInfo, "wal": walInfo, "shm": shmInfo, "journal": jrnInfo} {
		if parkedRecord(info) != nil {
			t.Errorf("%s stayed parked after ReleaseRegular(db)", name)
		}
	}
	if parkedRecord(otherInfo) == nil {
		t.Fatal("ReleaseRegular(db) closed an unrelated parked database")
	}
	if parkedRecord(nestedInfo) == nil {
		t.Fatal("ReleaseRegular(db) closed a database under a different directory")
	}

	if closed := ReleaseRegular(sub); closed != 1 {
		t.Fatalf("ReleaseRegular(%s) closed %d, want 1", sub, closed)
	}
	if parkedRecord(nestedInfo) != nil {
		t.Fatal("nested database stayed parked after ReleaseRegular(sub)")
	}
	if parkedRecord(otherInfo) == nil {
		t.Fatal("ReleaseRegular(sub) closed an unrelated parked database")
	}
}

func TestOpenRegularBoundsParkedDescriptorsByLRU(t *testing.T) {
	dir := t.TempDir()
	t.Cleanup(func() { ReleaseRegular(dir) })

	limit := parkedMost()
	total := limit + 8
	paths := make([]string, total)
	infos := make([]os.FileInfo, total)
	openClose := func(path string) os.FileInfo {
		t.Helper()
		f, info, err := OpenRegular(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		return info
	}
	for i := range total {
		paths[i] = filepath.Join(dir, fmt.Sprintf("db-%04d.db", i))
		if err := os.WriteFile(paths[i], sqliteMagic, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i := range limit {
		infos[i] = openClose(paths[i])
	}
	// Refresh db-0 so it is more recently used than db-1.
	infos[0] = openClose(paths[0])
	for i := limit; i < total; i++ {
		infos[i] = openClose(paths[i])
	}
	ReleaseRegular("")

	if count := parkedCount(); count > limit {
		t.Fatalf("parked descriptor count = %d, exceeds bound %d", count, limit)
	}
	if parkedRecord(infos[0]) == nil {
		t.Fatal("recently reused db-0 was evicted")
	}
	if parkedRecord(infos[1]) != nil {
		t.Fatal("least recently used db-1 was not evicted")
	}
}

func TestOwnDescriptorsIncludesOpenedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "probe.txt")
	if err := os.WriteFile(path, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	id, ok := fileIDOf(info)
	if !ok {
		t.Fatal("fileIDOf failed")
	}
	fd := rawFD(f)
	own, listed := OwnDescriptors()
	if !listed {
		t.Fatal("OwnDescriptors returned listed=false")
	}
	found := slices.ContainsFunc(own, func(d Descriptor) bool {
		return d.FD == fd && d.Dev == id.dev && d.Ino == id.ino
	})
	if !found {
		t.Fatalf("OwnDescriptors omitted fd %d (dev=%d ino=%d)", fd, id.dev, id.ino)
	}
}
