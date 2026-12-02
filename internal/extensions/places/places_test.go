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

// A folder of the tree, made with only its owner writing it, and the files given in it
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
	// Whatever the mask of new files says, only the owner writes the folders of the tree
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

// Which folders of a project are found, in which order, and what is refused
func TestProjectFolders(t *testing.T) {
	// Folders the tree makes are written by their owner alone, whatever mask the test runs under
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
		t.Fatalf("root of %s is %s, want %s", session, got, root)
	}
	found, refused := Find(session, root)
	if want := []string{"alpha@b", "delta@a", "gamma@a", "beta@repo"}; !reflect.DeepEqual(names(found), want) {
		t.Fatalf("found %v, want %v", names(found), want)
	}
	if found[3].Category != "tools" || found[3].Holder != plugins || found[0].Dir != filepath.Join(session, ".icebath", "plugins", "alpha") {
		t.Fatalf("found %+v", found)
	}
	says := map[string]string{
		filepath.Join(plugins, "alpha"):  "An extension of the name alpha nearer to where the session works",
		filepath.Join(plugins, "escape"): "It is a link that leads out of the project, to " + outside + ".",
		filepath.Join(plugins, "open"):   "Every user of this computer can change it, so they could put code of their own in it.",
	}
	if len(refused) != len(says) {
		t.Fatalf("refused %+v", refused)
	}
	for _, r := range refused {
		if want, ok := says[r.Dir]; !ok || !strings.Contains(r.Why, want) {
			t.Errorf("%s refused with %q, want %q", r.Dir, r.Why, want)
		}
	}

	// A folder of extensions others can change is refused whole
	shared := made(t, filepath.Join(base, "shared"), ".git/HEAD", ".icebath/plugins/one/extension.yaml")
	if err := os.Chmod(filepath.Join(shared, ".icebath", "plugins"), 0o777); err != nil {
		t.Fatal(err)
	}
	found, refused = Find(shared, Root(shared))
	if len(found) != 0 || len(refused) != 1 || !strings.Contains(refused[0].Why, "Every user of this computer can change "+
		filepath.Join(shared, ".icebath", "plugins")) {
		t.Fatalf("shared: found %v, refused %+v", names(found), refused)
	}

	// A folder in no repository is its own project, and a session outside the root given is its own project too
	lone := made(t, filepath.Join(base, "lone"), ".icebath/plugins/solo/extension.yaml")
	if Root(lone) != lone {
		t.Fatalf("root of a folder in no repository is %s", Root(lone))
	}
	found, _ = Find(lone, root)
	if !reflect.DeepEqual(names(found), []string{"solo@lone"}) {
		t.Fatalf("lone: %v", names(found))
	}
	if id, err := Identity(lone); err != nil || id == "" {
		t.Fatalf("identity %q %v", id, err)
	}
	if again, _ := Identity(lone); again != mustIdentity(t, lone) {
		t.Fatal("the identity of a folder changed")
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
