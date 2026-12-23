package backup

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

type growingSource struct {
	payload []byte
}

func (g growingSource) open(string) (io.ReadCloser, error) { return nil, os.ErrNotExist }
func (g growingSource) member(Entry) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(g.payload)), nil
}
func (g growingSource) names() []string { return []string{"shared/bomb.txt"} }
func (g growingSource) close() error    { return nil }

// patchZipCentralUncompressedSize replaces the 32-bit uncompressed size in the central directory header for targetName.
func patchZipCentralUncompressedSize(t *testing.T, zipPath, targetName string, oldSize, newSize uint32) {
	t.Helper()
	raw, err := os.ReadFile(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	sig := []byte{0x50, 0x4b, 0x01, 0x02}
	patched := 0
	for i := 0; i+46 <= len(raw); i++ {
		if !bytes.Equal(raw[i:i+4], sig) {
			continue
		}
		nameLen := int(binary.LittleEndian.Uint16(raw[i+28 : i+30]))
		if i+46+nameLen > len(raw) {
			continue
		}
		if string(raw[i+46:i+46+nameLen]) != targetName {
			continue
		}
		got := binary.LittleEndian.Uint32(raw[i+24 : i+28])
		if got != oldSize {
			t.Fatalf("central directory size for %s = %d, want %d", targetName, got, oldSize)
		}
		binary.LittleEndian.PutUint32(raw[i+24:i+28], newSize)
		patched++
	}
	if patched != 1 {
		t.Fatalf("patched %d central directory headers for %s, want 1", patched, targetName)
	}
	if err := os.WriteFile(zipPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRestoreAndVerifyRefuseMissizedAndSymlinkMembers(t *testing.T) {
	ctx := t.Context()

	t.Run("member longer than manifest size", func(t *testing.T) {
		b := planHost(t)
		longData := []byte("this payload is much longer than the manifest claims")
		archive := filepath.Join(t.TempDir(), "longer.zip")
		m := handMade("longer", Entry{
			Name:   "shared/notes.txt",
			Size:   10,
			Mode:   0o600,
			Digest: sha256Hex(longData),
			Kind:   State.String(),
		})
		writeUnsignedArchive(t, archive, m, map[string][]byte{"shared/notes.txt": longData})

		_, err := b.Restore(ctx, archive, Restoring{Trust: true, Others: true}, nil)
		if err == nil || !strings.Contains(err.Error(), "does not match the size recorded in the backup manifest") {
			t.Fatalf("Restore(longer) = %v, want missized refusal", err)
		}
		if fsx.Lexists(filepath.Join(b.root(), "notes.txt")) {
			t.Fatal("Restore wrote destination file despite missized member")
		}
		if entries, _ := os.ReadDir(b.own()); slices.ContainsFunc(entries, func(e os.DirEntry) bool {
			return scratchName().MatchString(e.Name())
		}) {
			t.Fatalf("Restore left scratch folder in %s: %v", b.own(), entries)
		}
	})

	t.Run("member shorter than manifest size", func(t *testing.T) {
		b := planHost(t)
		shortData := []byte("short")
		archive := filepath.Join(t.TempDir(), "shorter.zip")
		m := handMade("shorter", Entry{
			Name:   "shared/notes.txt",
			Size:   50,
			Mode:   0o600,
			Digest: sha256Hex(shortData),
			Kind:   State.String(),
		})
		writeUnsignedArchive(t, archive, m, map[string][]byte{"shared/notes.txt": shortData})

		_, err := b.Restore(ctx, archive, Restoring{Trust: true, Others: true}, nil)
		if err == nil || !strings.Contains(err.Error(), "does not match the size recorded in the backup manifest") {
			t.Fatalf("Restore(shorter) = %v, want missized refusal", err)
		}
		if fsx.Lexists(filepath.Join(b.root(), "notes.txt")) {
			t.Fatal("Restore wrote destination file despite shorter member")
		}
	})

	t.Run("zip header matches manifest size but deflate stream is longer", func(t *testing.T) {
		b := planHost(t)
		actual := bytes.Repeat([]byte("A"), 64)
		archive := filepath.Join(t.TempDir(), "stream-over.zip")

		f, err := os.Create(archive)
		if err != nil {
			t.Fatal(err)
		}
		zw := zip.NewWriter(f)
		m := handMade("stream-over", Entry{
			Name:   "shared/bomb.txt",
			Size:   10,
			Mode:   0o600,
			Digest: sha256Hex(actual[:10]),
			Kind:   State.String(),
		})
		rawManifest, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		mw, err := zw.Create(manifestName)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mw.Write(rawManifest); err != nil {
			t.Fatal(err)
		}
		bw, err := zw.CreateHeader(&zip.FileHeader{Name: "shared/bomb.txt", Method: zip.Deflate})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bw.Write(actual); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		patchZipCentralUncompressedSize(t, archive, "shared/bomb.txt", uint32(len(actual)), 10)

		verdict, err := b.Verify(ctx, archive, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(verdict.Problems, func(p string) bool {
			return strings.Contains(p, "shared/bomb.txt") &&
				(strings.Contains(p, "does not match the size recorded in the backup manifest") || strings.Contains(p, "zip: not a valid zip file"))
		}) {
			t.Fatalf("Verify problems = %v, want bounded-read refusal for shared/bomb.txt", verdict.Problems)
		}

		_, err = b.Restore(ctx, archive, Restoring{Trust: true, Others: true}, nil)
		if err == nil || !strings.Contains(err.Error(), "shared/bomb.txt") {
			t.Fatalf("Restore(stream-over) = %v, want bounded-read refusal for shared/bomb.txt", err)
		}
		if fsx.Lexists(filepath.Join(b.root(), "bomb.txt")) {
			t.Fatal("Restore wrote file despite stream exceeding manifest size")
		}

		// Also exercise bounded()/over() directly with a source whose stream exceeds the manifest size without archive/zip intercepting first.
		entry := Entry{Name: "shared/bomb.txt", Size: 10, Mode: 0o600, Digest: sha256Hex(actual[:10]), Kind: State.String()}
		src := growingSource{payload: actual}
		if problem := b.check(ctx, src, entry, t.TempDir()); !strings.Contains(problem, "does not match the size recorded in the backup manifest") {
			t.Fatalf("check(growing stream) = %q, want missized refusal", problem)
		}
		dest := filepath.Join(b.root(), "bomb.txt")
		if why := b.put(ctx, src, writing{part: b.root(), at: dest, entry: entry}, true, false, &putting{}); !strings.Contains(why, "does not match the size recorded in the backup manifest") {
			t.Fatalf("put(growing stream) = %q, want missized refusal", why)
		}
		if fsx.Lexists(dest) {
			t.Fatal("put wrote file despite growing stream exceeding manifest size")
		}
	})

	t.Run("snapshot folder member that is wrong size or a symlink", func(t *testing.T) {
		b := planHost(t)
		b.Register(fixedKept{{Path: "note.txt", Shared: true, Kind: State}})
		if err := os.WriteFile(filepath.Join(b.root(), "note.txt"), []byte("hello"), 0o600); err != nil {
			t.Fatal(err)
		}
		id, err := b.Snapshot(ctx, "snap")
		if err != nil {
			t.Fatal(err)
		}
		snapDir := b.snapshotDir(id)
		memberPath := filepath.Join(snapDir, "shared", "note.txt")

		// Wrong size in snapshot folder is refused.
		if err := os.WriteFile(memberPath, []byte("hello-extra-bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Restore(ctx, snapDir, Restoring{Others: true}, nil); err == nil ||
			!strings.Contains(err.Error(), "does not match the size recorded in the backup manifest") {
			t.Fatalf("Restore(snapshot wrong size) = %v, want missized refusal", err)
		}

		// Symlink member in snapshot folder is refused.
		target := filepath.Join(t.TempDir(), "real.txt")
		if err := os.WriteFile(target, []byte("hello"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(memberPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, memberPath); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, err := b.Restore(ctx, snapDir, Restoring{Others: true}, nil); err == nil ||
			!strings.Contains(err.Error(), "is missing") {
			t.Fatalf("Restore(snapshot symlink member) = %v, want refusal", err)
		}
		if _, err := (folder{dir: snapDir}).member(Entry{Name: "shared/note.txt", Size: 5}); err == nil ||
			!strings.Contains(err.Error(), "is not a file") {
			t.Fatalf("folder.member(symlink) = %v, want not-a-file error", err)
		}
	})
}

type scratchObserver struct {
	seen []string
}

func (o *scratchObserver) Keeps(*config.Config) []Kept { return nil }

func (o *scratchObserver) Check(_ context.Context, _ *config.Config, _ Kept, path string) string {
	o.seen = append(o.seen, filepath.Dir(path))
	return ""
}

func deadPID(t *testing.T) int {
	t.Helper()
	for pid := 999999; pid > 50000; pid -= 137 {
		if proc.Gone(pid) {
			return pid
		}
	}
	t.Skip("could not find an unused PID for dead-PID sweep check")
	return 0
}

func TestVerifyAndRestoreUseBackupsScratchFolderAndCheckFreeSpace(t *testing.T) {
	ctx := t.Context()
	b := planHost(t)
	obs := &scratchObserver{}
	b.Register(obs)
	b.Register(fixedKept{{Path: "state.db", Shared: true, Kind: State, Database: true, Title: "State"}})

	dbPath := filepath.Join(b.root(), "state.db")
	run(t, dbPath, `PRAGMA journal_mode = WAL`, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('good')`)
	id, err := b.Snapshot(ctx, "db-snap")
	if err != nil {
		t.Fatal(err)
	}
	snapDir := b.snapshotDir(id)

	gone := deadPID(t)
	staleDir := filepath.Join(b.own(), ".icebath-check-"+strconv.Itoa(gone)+"-12345")
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatal(err)
	}

	verdict, err := b.Verify(ctx, snapDir, nil)
	if err != nil || !verdict.Whole() {
		t.Fatalf("Verify = (%+v, %v), want Whole", verdict, err)
	}
	if len(obs.seen) != 1 {
		t.Fatalf("Checker saw %d scratch dirs, want 1", len(obs.seen))
	}
	verifyScratch := obs.seen[0]
	if filepath.Dir(verifyScratch) != b.own() || !scratchName().MatchString(filepath.Base(verifyScratch)) {
		t.Fatalf("Verify scratch dir = %q, want .icebath-check-<pid>-* under %q", verifyScratch, b.own())
	}
	if fsx.Lexists(verifyScratch) {
		t.Fatalf("Verify left scratch dir %q behind", verifyScratch)
	}
	if fsx.Lexists(staleDir) {
		t.Fatalf("Verify did not sweep stale scratch dir %q", staleDir)
	}

	// Same scratch lifecycle for Restore, including dead-PID sweep.
	staleRestore := filepath.Join(b.own(), ".icebath-check-"+strconv.Itoa(gone)+"-67890")
	if err := os.MkdirAll(staleRestore, 0o700); err != nil {
		t.Fatal(err)
	}
	obs.seen = nil
	out, err := b.Restore(ctx, snapDir, Restoring{Others: true}, nil)
	if err != nil || len(out.Failed) != 0 {
		t.Fatalf("Restore = (%+v, %v), want success", out, err)
	}
	if len(obs.seen) != 1 {
		t.Fatalf("Restore Checker saw %d scratch dirs, want 1", len(obs.seen))
	}
	restoreScratch := obs.seen[0]
	if filepath.Dir(restoreScratch) != b.own() || !scratchName().MatchString(filepath.Base(restoreScratch)) {
		t.Fatalf("Restore scratch dir = %q, want .icebath-check-<pid>-* under %q", restoreScratch, b.own())
	}
	if fsx.Lexists(restoreScratch) {
		t.Fatalf("Restore left scratch dir %q behind", restoreScratch)
	}
	if fsx.Lexists(staleRestore) {
		t.Fatalf("Restore did not sweep stale scratch dir %q", staleRestore)
	}

	// With less free space than the database, both Verify and Restore fail cleanly and write nothing.
	prevDisk := scratchDisk
	scratchDisk = func(string) (int64, int64, bool) { return 10, 10, true }
	t.Cleanup(func() { scratchDisk = prevDisk })

	run(t, dbPath, `UPDATE kept SET word = 'after-change'`)
	if _, err := b.Verify(ctx, snapDir, nil); err == nil ||
		!strings.Contains(err.Error(), "requires") || !strings.Contains(err.Error(), "of free space") {
		t.Fatalf("Verify with low free space = %v, want free-space refusal", err)
	}
	if _, err := b.Restore(ctx, snapDir, Restoring{Others: true}, nil); err == nil ||
		!strings.Contains(err.Error(), "requires") || !strings.Contains(err.Error(), "of free space") {
		t.Fatalf("Restore with low free space = %v, want free-space refusal", err)
	}
	if got, _ := word(t, dbPath); got != "after-change" {
		t.Fatalf("low-space Restore modified live DB to %q, want after-change", got)
	}
	if entries, _ := os.ReadDir(b.own()); slices.ContainsFunc(entries, func(e os.DirEntry) bool {
		return scratchName().MatchString(e.Name())
	}) {
		t.Fatalf("low-space check left scratch folder in %s: %v", b.own(), entries)
	}
}
