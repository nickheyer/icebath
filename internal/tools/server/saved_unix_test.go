//go:build unix

package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
)

// TestSavedRefusesALinkSwappedInAfterTheResultWasStored verifies that a saved file replaced by a link after its result was stored is
// not read, whether the link leads out of the profile or to another file of the profile outside its cache folders, and that a cache
// folder replaced by a link that leads out of the profile is not read through either.
func TestSavedRefusesALinkSwappedInAfterTheResultWasStored(t *testing.T) {
	h := newSavedHost(t)
	outsideFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("outside the profile"), 0o600); err != nil {
		t.Fatal(err)
	}
	keys := filepath.Join(h.cfg.ProfileDir("default"), ".env")
	if err := os.WriteFile(keys, []byte("TOKEN=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{outsideFile, keys} {
		block, path := h.spilled(t, "default", strings.Repeat("l", 5000))
		session, message := h.stored(t, "default", "terminal", block)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		parts, err := h.read(t, &toolsv1.SavedRequest{SessionId: session, Message: message, Path: path})
		refused(t, "a link to "+target, err, connect.CodePermissionDenied)
		if len(parts) > 0 {
			t.Errorf("a link to %s sent %v", target, parts)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	block, path := h.spilled(t, "default", strings.Repeat("f", 5000))
	session, message := h.stored(t, "default", "terminal", block)
	elsewhere := t.TempDir()
	if err := os.WriteFile(filepath.Join(elsewhere, filepath.Base(path)), []byte("a folder outside the profile"), 0o600); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Dir(path)
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, folder); err != nil {
		t.Fatal(err)
	}
	parts, err := h.read(t, &toolsv1.SavedRequest{SessionId: session, Message: message, Path: path})
	refused(t, "a cache folder linked out of the profile", err, connect.CodePermissionDenied)
	if len(parts) > 0 {
		t.Errorf("a cache folder linked out of the profile sent %v", parts)
	}
}
