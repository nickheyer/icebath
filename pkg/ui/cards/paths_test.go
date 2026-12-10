package cards

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPathsCompleted(t *testing.T) {
	dir := t.TempDir()
	for _, folder := range []string{"alpha", "alpine", "beta", "ünïcode-one", "ünïcode-two"} {
		if err := os.Mkdir(filepath.Join(dir, folder), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "beta", "notes.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sep := string(os.PathListSeparator)
	for typed, want := range map[string]string{
		// Single match completes fully; multiple matches complete to their common prefix.
		dir + "/b":     dir + "/beta/",
		dir + "/al":    dir + "/alp",
		dir + "/beta/": dir + "/beta/",
		// Common prefix trims at rune boundaries.
		dir + "/ü": dir + "/ünïcode-",
		// In PATH-separated lists, only the final path segment is completed.
		dir + "/alpha" + sep + dir + "/be":               dir + "/alpha" + sep + dir + "/beta/",
		"/nowhere/at/all" + sep + dir + "/alpi":          "/nowhere/at/all" + sep + dir + "/alpine/",
		dir + "/alpha" + sep + dir + "/beta" + sep + "~": dir + "/alpha" + sep + dir + "/beta" + sep + "~/",
	} {
		form := NewForm(&Env{ProjectDir: dir}, FormSpec{Fields: []Field{{ID: "path", Value: typed, Path: PathFolder}}})
		// Drain async folder reads and retry completion until ready.
		for read := form.complete(); read != nil; {
			_, read = form.Update(read())
		}
		if got := form.Values()["path"]; got != want {
			t.Errorf("%q completed to %q, want %q", typed, got, want)
		}
	}
	// Files appear for PathFile but are excluded for PathFolder.
	for kind, want := range map[PathKind]int{PathFile: 1, PathFolder: 0} {
		var folders Folders
		offers, ready, read := folders.Offers(nil, dir+"/beta/no", dir, kind, 10)
		if !ready {
			read()
			offers, _, _ = folders.Offers(nil, dir+"/beta/no", dir, kind, 10)
		}
		if got := len(offers); got != want {
			t.Errorf("kind %d: %d offers for a file, want %d", kind, got, want)
		}
	}
}
