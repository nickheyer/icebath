//go:build !windows

package sessions

import (
	"os"
	"path/filepath"
	"testing"
)

// A path that reaches the settings folder ICEBATH_HOME named when the tests started through a link is refused as the folder itself is,
// and a path through a link to a folder beside it passes
func TestALinkIntoTheHomeTheVariableNamedIsRefused(t *testing.T) {
	root := t.TempDir()
	home, beside := filepath.Join(root, "home"), filepath.Join(root, "beside")
	for _, dir := range []string{home, beside} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	useStartHome(t, home)
	for link, refused := range map[string]bool{filepath.Join(root, "to-home"): true, filepath.Join(root, "to-beside"): false} {
		target := beside
		if refused {
			target = home
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if err := isolated(filepath.Join(link, "profiles", "work", "sessions.db")); (err != nil) != refused {
			t.Errorf("isolated through %s = %v, want refused %t", link, err, refused)
		}
	}
}
