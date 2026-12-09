package languages

import (
	"fmt"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/languages/internal/guard"
)

// Reads the tree once with the host's facts. The folders in another speaker's domains file are for that speaker's tests, which read them
// with its own facts
var read = sync.OnceValues(func() (*guard.Tree, error) {
	root, err := guard.Root()
	if err != nil {
		return nil, err
	}
	speakers, err := guard.Speakers(root)
	if err != nil {
		return nil, err
	}
	var own guard.Speaker
	var others []string
	for _, s := range speakers {
		if s.Catalogs == guard.Host {
			own = s
			continue
		}
		others = append(others, s.Folders()...)
	}
	if own.Catalogs == "" {
		return nil, fmt.Errorf("%s lacks its domains file", guard.Host)
	}
	return guard.Read(root, "", guard.Facts{Copy: guard.HostCopy(), Domains: own.Domains}, others, nil)
})

// The tree the host reads. The test skips while the tree can't be read or a Go file in it does not parse, which
// TestEveryGoFileParses reports alone, so one broken file is one failure
func readTree(t *testing.T) *guard.Tree {
	t.Helper()
	tr, err := read()
	if why := guard.Skip(tr, err); why != "" {
		t.Skip(why)
	}
	return tr
}

// The host's catalogs file by file, read once, and the files that do not parse
var hostFiles = sync.OnceValues(func() (guard.Files, []string) {
	root, err := guard.Root()
	if err != nil {
		return nil, []string{err.Error()}
	}
	return guard.LoadCatalogs(root, guard.Host)
})

// The host's catalogs for a test that checks their words. The test skips while a file does not parse, which TestCatalogFilesAreWhole
// reports alone
func readCatalogs(t *testing.T) guard.Files {
	t.Helper()
	files, problems := hostFiles()
	if len(problems) > 0 {
		t.Skipf("%d catalog files do not parse, and TestCatalogFilesAreWhole lists them", len(problems))
	}
	return files
}

// Every Go file in the tree parses, so the guard can read what the tree says. Fails naming each file that does not parse with its place
// and the reason, or why the tree could not be read. The other checks skip meanwhile, so one broken file is one failure
func TestEveryGoFileParses(t *testing.T) {
	tr, err := read()
	if err != nil {
		t.Fatalf("the tree could not be read for the catalogs: %v", err)
	}
	for _, unread := range tr.Unread {
		t.Errorf("%s: this file does not parse, so the guard can't check the catalogs against it", unread)
	}
}

// In the folders the host's domains file marks whole, every sentence for people goes through a message: no capitalized sentence goes
// to errors.New, fmt.Errorf, connect.NewError, a toast, a hub's Fail or Busy, wm.Notify, Tell or TellIn, or comes back from a slash
// command. Fails naming the file and the sentence
func TestNoTextLeftOutside(t *testing.T) {
	for _, outside := range readTree(t).Outside {
		t.Error(outside.String())
	}
}

// The types from a build that builds the file decide every call by a message's name: a message when it calls a message function in
// pkg/lang, a language's method, or a method on an interface or type parameter a language satisfies, and no message for any other call.
// Fails naming the file and line for each call on a receiver its build could not type, and for each call in a file that no build for any
// platform, cgo setting and tag set builds, with the reason
func TestEveryMessageCallIsTyped(t *testing.T) {
	for _, call := range readTree(t).Untyped {
		t.Error(call.String())
	}
}
