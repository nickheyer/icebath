//go:build !windows

package places

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

// made creates a directory tree with owner-only write permissions and the specified files.
func made(t *testing.T, dir string, files ...string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		path := filepath.Join(dir, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("name: x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Enforce owner-only write permissions regardless of the process umask.
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			err = os.Chmod(path, 0o755)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func names(found []Found) []string {
	var out []string
	for _, f := range found {
		out = append(out, f.Name+"@"+filepath.Base(f.At))
	}
	return out
}

// TestProjectFolders verifies extension discovery order, category nesting, overrides, and refusal reasons.
func TestProjectFolders(t *testing.T) {
	// Keep created directories writable only by the owner regardless of the test umask.
	defer syscall.Umask(syscall.Umask(0o022))
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := made(t, filepath.Join(base, "repo"), ".git/HEAD")
	session := made(t, filepath.Join(root, "a", "b"))
	plugins := filepath.Join(root, ".icebath", "plugins")
	made(t, plugins, "alpha/extension.yaml", "tools/beta/extension.yaml", "notes/readme.md")
	made(t, filepath.Join(session, ".icebath", "plugins"), "alpha/extension.yaml")
	made(t, filepath.Join(root, "a", ".icebath", "plugins"), "gamma/plugin.json", "__pycache__/extension.yaml",
		".claude-plugin/plugin.json", "delta/.claude-plugin/plugin.json")
	outside := made(t, filepath.Join(base, "elsewhere", "escape"), "extension.yaml")
	if err := os.Symlink(outside, filepath.Join(plugins, "escape")); err != nil {
		t.Fatal(err)
	}
	open := made(t, filepath.Join(plugins, "open"), "extension.yaml")
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}

	if got := Root(session); got != root {
		t.Fatalf("Root(%s) = %s, want %s", session, got, root)
	}
	found, refused := Find(session, root)
	if want := []string{"alpha@b", "delta@a", "gamma@a", "beta@repo"}; !reflect.DeepEqual(names(found), want) {
		t.Fatalf("found %v, want %v", names(found), want)
	}
	if found[3].Category != "tools" || found[3].Holder != plugins || found[0].Dir != filepath.Join(session, ".icebath", "plugins", "alpha") {
		t.Fatalf("found %+v", found)
	}
	says := map[string]string{
		filepath.Join(plugins, "alpha"):  "Overridden by a closer extension named alpha",
		filepath.Join(plugins, "escape"): "Symlink points outside the project to " + outside + ".",
		filepath.Join(plugins, "open"):   "Any user on this computer can modify this directory and add untrusted code.",
	}
	if len(refused) != len(says) {
		t.Fatalf("refused %+v", refused)
	}
	for _, r := range refused {
		if want, ok := says[r.Dir]; !ok || !strings.Contains(r.Why, want) {
			t.Errorf("%s refused with %q, want %q", r.Dir, r.Why, want)
		}
	}

	// A plugins directory writable by others must be refused completely.
	shared := made(t, filepath.Join(base, "shared"), ".git/HEAD", ".icebath/plugins/one/extension.yaml")
	if err := os.Chmod(filepath.Join(shared, ".icebath", "plugins"), 0o777); err != nil {
		t.Fatal(err)
	}
	found, refused = Find(shared, Root(shared))
	if len(found) != 0 || len(refused) != 1 || !strings.Contains(refused[0].Why, "Any user on this computer can modify "+
		filepath.Join(shared, ".icebath", "plugins")) {
		t.Fatalf("shared: found %v, refused %+v", names(found), refused)
	}

	// A directory outside any git repository is treated as its own project root.
	lone := made(t, filepath.Join(base, "lone"), ".icebath/plugins/solo/extension.yaml")
	if Root(lone) != lone {
		t.Fatalf("Root(%s) = %s, want %s", lone, Root(lone), lone)
	}
	found, _ = Find(lone, root)
	if !reflect.DeepEqual(names(found), []string{"solo@lone"}) {
		t.Fatalf("lone: %v", names(found))
	}
	if id, err := Identity(lone); err != nil || id == "" {
		t.Fatalf("Identity(%q) = %q, %v", lone, id, err)
	}
	if again, _ := Identity(lone); again != mustIdentity(t, lone) {
		t.Fatal("directory identity changed between calls")
	}
}

func mustIdentity(t *testing.T, dir string) string {
	t.Helper()
	id, err := Identity(dir)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
