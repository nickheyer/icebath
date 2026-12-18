package cards

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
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

// TestServedPathsCompleteNothingWhileTheServerIsElsewhere verifies that a path the server reads completes from this computer's files
// while the server shares them, and completes nothing, with help naming whose files the path is on, while the server runs on another
// computer. A path field the window reads keeps completing.
func TestServedPathsCompleteNothingWhileTheServerIsElsewhere(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "beta"), 0o700); err != nil {
		t.Fatal(err)
	}
	completed := func(env *Env, served bool) (*Form, string) {
		form := NewForm(env, FormSpec{Fields: []Field{{ID: "path", Value: dir + "/b", Path: PathFolder, Served: served}}})
		for read := form.complete(); read != nil; {
			_, read = form.Update(read())
		}
		return form, form.Values()["path"]
	}
	if _, got := completed(&Env{ProjectDir: dir}, true); got != dir+"/beta/" {
		t.Errorf("a served path with the server on this computer completed to %q, want %q", got, dir+"/beta/")
	}
	form, got := completed(&Env{ProjectDir: dir, Elsewhere: true}, true)
	if got != dir+"/b" {
		t.Errorf("a served path with the server elsewhere completed to %q, want it left as typed", got)
	}
	if form.Answers("form.complete") {
		t.Error("Tab is offered for path completion on a served path while the server is elsewhere")
	}
	if help := form.fields[0].Help; help != servedElsewhere {
		t.Errorf("served path help = %q, want %q", help, servedElsewhere)
	}
	if _, got := completed(&Env{ProjectDir: dir, Elsewhere: true}, false); got != dir+"/beta/" {
		t.Errorf("a path the window reads completed to %q with the server elsewhere, want %q", got, dir+"/beta/")
	}
}

func TestPathOffersSkipControlCharactersAndEscapes(t *testing.T) {
	const evil = "a\x1b_Ga=d\x1b\\b"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "alpha.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(filepath.Join(dir, evil), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a\nb"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		var folders Folders
		offers, ready, read := folders.Offers(nil, dir+"/a", dir, PathFile, 10)
		if !ready {
			read()
			offers, _, _ = folders.Offers(nil, dir+"/a", dir, PathFile, 10)
		}
		for _, offer := range offers {
			if strings.ContainsRune(offer.Display, '\x1b') || strings.ContainsRune(offer.Display, '\n') {
				t.Errorf("offer display contains control character: %q", offer.Display)
			}
		}
		if len(offers) != 1 || offers[0].Display != "alpha.txt" {
			t.Fatalf("offers = %+v, want only alpha.txt", offers)
		}
	}

	// Verify cached entries with escape sequences or bidi controls are skipped on every OS.
	now := time.Now()
	folders := Folders{read: map[string]*folder{
		dir + string(filepath.Separator): {
			at:    now,
			asked: now,
			entries: []pathEntry{
				{name: evil},
				{name: "alpha.txt"},
				{name: "a\u202eb"},
			},
		},
	}}
	offers, ready, _ := folders.Offers(nil, dir+string(filepath.Separator)+"a", dir, PathFile, 10)
	if !ready || len(offers) != 1 || offers[0].Display != "alpha.txt" {
		t.Fatalf("cached offers = %+v (ready=%v), want only alpha.txt", offers, ready)
	}
}
