package languages

import (
	"fmt"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/languages/internal/guard"
)

// read parses and type-checks the repository tree once, excluding directories owned by other speakers.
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
		return nil, fmt.Errorf("%s is missing domains.yaml", guard.Host)
	}
	return guard.Read(root, "", guard.Facts{Copy: guard.HostCopy(), Domains: own.Domains}, others, nil)
})

// readTree returns the scanned source tree or skips if parsing failed (reported by TestEveryGoFileParses).
func readTree(t *testing.T) *guard.Tree {
	t.Helper()
	tr, err := read()
	if why := guard.Skip(tr, err); why != "" {
		t.Skip(why)
	}
	return tr
}

// hostFiles loads all host catalog files once.
var hostFiles = sync.OnceValues(func() (guard.Files, []string) {
	root, err := guard.Root()
	if err != nil {
		return nil, []string{err.Error()}
	}
	return guard.LoadCatalogs(root, guard.Host)
})

// readCatalogs returns loaded host catalogs or skips if any catalog file failed to parse.
func readCatalogs(t *testing.T) guard.Files {
	t.Helper()
	files, problems := hostFiles()
	if len(problems) > 0 {
		t.Skipf("%d catalog files failed to parse (reported by TestCatalogFilesAreWhole)", len(problems))
	}
	return files
}

// TestEveryGoFileParses verifies that all Go source files in the scanned tree parse cleanly.
func TestEveryGoFileParses(t *testing.T) {
	tr, err := read()
	if err != nil {
		t.Fatalf("failed to load source tree: %v", err)
	}
	for _, unread := range tr.Unread {
		t.Errorf("%s: failed to parse Go file", unread)
	}
}

// TestNoTextLeftOutside verifies that user-facing sentences in whole domains use localization calls.
func TestNoTextLeftOutside(t *testing.T) {
	for _, outside := range readTree(t).Outside {
		t.Error(outside.String())
	}
}

// TestEveryMessageCallIsTyped verifies that every potential localization call is resolved by at least one build target.
func TestEveryMessageCallIsTyped(t *testing.T) {
	for _, call := range readTree(t).Untyped {
		t.Error(call.String())
	}
}
