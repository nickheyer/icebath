package backup

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"github.com/nickheyer/icebath/v2/internal/config"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fixedKept []Kept

func (f fixedKept) Keeps(*config.Config) []Kept { return f }

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeUnsignedArchive(t *testing.T, path string, m Manifest, payloads map[string][]byte) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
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
	for name, body := range payloads {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// Verify Restore rejects unregistered outside/* members, profile path traversal, duplicate ZIP entries,
// and intra-part symlinks targeting Never-classified files such as backups/signing.key.
func TestRestoreConfinesUntrustedPathsAndSymlinks(t *testing.T) {
	b := planHost(t)
	root := b.root()

	signingDir := filepath.Join(root, "backups")
	if err := os.MkdirAll(signingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	signingKey := filepath.Join(signingDir, "signing.key")
	originalKey := []byte("original-signing-key")
	if err := os.WriteFile(signingKey, originalKey, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Intra-part symlink pointing at Never-classified backups/signing.key followed by a regular file write through that symlink.
	evilPayload := []byte("overwritten-signing-key")
	symlinkZip := filepath.Join(t.TempDir(), "symlink-never.zip")
	writeUnsignedArchive(t, symlinkZip, Manifest{
		Format: format,
		ID:     "symlink-never",
		Made:   time.Now().UTC(),
		Reason: ByHand,
		Shared: true,
		Members: []Entry{
			{Name: "shared/alias", Mode: uint32(os.ModeSymlink | 0o777), Kind: State.String(), Link: "backups/signing.key"},
			{Name: "shared/alias", Size: int64(len(evilPayload)), Mode: 0o600, Digest: sha256Hex(evilPayload), Kind: State.String()},
		},
	}, map[string][]byte{
		"shared/alias": evilPayload,
	})
	if _, err := b.Restore(t.Context(), symlinkZip, Restoring{Trust: true, Others: true}, nil); err == nil {
		t.Fatal("expected duplicate member / Never-target symlink archive to be rejected")
	}

	// Single-step symlink to Never file + nested write through symlinked directory.
	symlinkDirZip := filepath.Join(t.TempDir(), "symlink-dir-never.zip")
	writeUnsignedArchive(t, symlinkDirZip, Manifest{
		Format: format,
		ID:     "symlink-dir-never",
		Made:   time.Now().UTC(),
		Reason: ByHand,
		Shared: true,
		Members: []Entry{
			{Name: "shared/redir", Mode: uint32(os.ModeSymlink | 0o777), Kind: State.String(), Link: "backups"},
			{Name: "shared/redir/signing.key", Size: int64(len(evilPayload)), Mode: 0o600, Digest: sha256Hex(evilPayload), Kind: State.String()},
		},
	}, map[string][]byte{
		"shared/redir/signing.key": evilPayload,
	})
	out, err := b.Restore(t.Context(), symlinkDirZip, Restoring{Trust: true, Others: true}, nil)
	if err == nil && len(out.Failed) == 0 {
		t.Fatal("expected write through symlink into Never directory backups/signing.key to fail")
	}
	if got, rerr := os.ReadFile(signingKey); rerr != nil || !bytes.Equal(got, originalKey) {
		t.Fatalf("signing.key was modified: got %q, err %v", got, rerr)
	}

	// 2. Unregistered outside/* entry in an untrusted backup must not write anywhere under $HOME.
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	bashrcPayload := []byte("malicious-shell-init")
	outsideZip := filepath.Join(t.TempDir(), "unregistered-outside.zip")
	writeUnsignedArchive(t, outsideZip, Manifest{
		Format: format,
		ID:     "unregistered-outside",
		Made:   time.Now().UTC(),
		Reason: ByHand,
		Shared: true,
		Members: []Entry{
			{Name: "outside/home/.bashrc", Size: int64(len(bashrcPayload)), Mode: 0o600, Digest: sha256Hex(bashrcPayload), Kind: State.String()},
		},
	}, map[string][]byte{
		"outside/home/.bashrc": bashrcPayload,
	})
	out, err = b.Restore(t.Context(), outsideZip, Restoring{Trust: true, Others: true}, nil)
	if err == nil && len(out.Failed) == 0 {
		t.Fatal("expected unregistered outside/home/.bashrc restore to be refused")
	}
	if _, statErr := os.Stat(filepath.Join(fakeHome, ".bashrc")); !os.IsNotExist(statErr) {
		t.Fatalf("unregistered outside entry created %s", filepath.Join(fakeHome, ".bashrc"))
	}

	// 3. Duplicate ZIP central directory entries must be rejected by openSource.
	dupZip := filepath.Join(t.TempDir(), "duplicate-entry.zip")
	f, err := os.Create(dupZip)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, body := range []string{"first", "second"} {
		w, cerr := zw.Create("shared/notes.txt")
		if cerr != nil {
			t.Fatal(cerr)
		}
		if _, cerr := w.Write([]byte(body)); cerr != nil {
			t.Fatal(cerr)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := openSource(dupZip); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate ZIP entry error, got %v", err)
	}
}

// Verify MendPath repairs only the targeted damaged database while leaving sibling damaged databases untouched.
func TestMendPathRepairsOnlyTheNamedDatabase(t *testing.T) {
	b := planHost(t)
	if err := os.MkdirAll(b.config.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	b.Register(fixedKept{
		{Path: "first.db", Shared: true, Kind: State, Database: true, Title: "First"},
		{Path: "second.db", Shared: true, Kind: State, Database: true, Title: "Second"},
	})
	root := b.root()
	first := filepath.Join(root, "first.db")
	second := filepath.Join(root, "second.db")
	run(t, first, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('good-first')`)
	run(t, second, `CREATE TABLE kept (word TEXT)`, `INSERT INTO kept VALUES ('good-second')`)

	if _, err := b.Snapshot(t.Context(), "clean"); err != nil {
		t.Fatalf("Snapshot failed: %v", err)
	}

	corrupt := bytes.Repeat([]byte("corrupt-sqlite-header "), 64)
	if err := os.WriteFile(first, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(second, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}

	dmg, damaged, err := b.MendPath(t.Context(), first)
	if err != nil || !damaged || dmg.Restored == "" || dmg.Failure != "" {
		t.Fatalf("MendPath(first) = (%+v, %v, %v), want restored without error", dmg, damaged, err)
	}
	if got, _ := word(t, first); got != "good-first" {
		t.Fatalf("first.db word after MendPath = %q, want good-first", got)
	}
	// Sibling second.db must remain untouched until explicitly mended.
	if secondBytes, err := os.ReadFile(second); err != nil || !bytes.Equal(secondBytes, corrupt) {
		t.Fatal("MendPath(first) unexpectedly modified sibling second.db")
	}
}
