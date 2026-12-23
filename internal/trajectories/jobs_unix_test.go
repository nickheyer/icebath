//go:build !windows

package trajectories

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

func TestLocatedSpellsALinkedPathBelowTheProfile(t *testing.T) {
	root := fsx.Resolved(t.TempDir())
	realDir := filepath.Join(root, "real")
	alphaDir := filepath.Join(realDir, "profiles", "alpha")
	if err := os.MkdirAll(alphaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(alphaDir, "x.jsonl")
	if err := os.WriteFile(file, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(root, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	got := located(filepath.Join(linkDir, "profiles", "alpha", "x.jsonl"), alphaDir)
	if got != file {
		t.Fatalf("located(linked path) = %q, want %q", got, file)
	}

	outside := filepath.Join(root, "outside", "y.jsonl")
	if got := located(outside, alphaDir); got != outside {
		t.Fatalf("located(outside) = %q, want %q", got, outside)
	}

	t.Chdir(root)
	rel := located("relative.jsonl", alphaDir)
	if !filepath.IsAbs(rel) {
		t.Fatalf("located(relative) = %q, want absolute path", rel)
	}
}
