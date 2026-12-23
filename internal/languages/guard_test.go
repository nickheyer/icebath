package languages

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/languages/internal/guard"
)

// guardDir is the testdata directory containing guard fixture packages.
const guardDir = "internal/languages/testdata/guard"

// TestGuardTellsALanguage verifies that guard distinguishes *lang.Language receivers from
// unrelated types across all Go call forms, build tags, and "// want" fixture expectations.
func TestGuardTellsALanguage(t *testing.T) {
	root, err := guard.Root()
	if err != nil {
		t.Fatal(err)
	}
	wrong, err := guard.Proof(root, guardDir, guard.Facts{Copy: guard.HostCopy()})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range wrong {
		t.Error(line)
	}
}
