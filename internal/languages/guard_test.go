package languages

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/languages/internal/guard"
)

// Folder with the Go files that prove the guard, read as a separate tree
const guardDir = "internal/languages/testdata/guard"

// The guard tells a language from any other receiver, both ways, on the Go files in testdata/guard read as a separate tree with the
// host's facts. Another type's As and T are not messages, under any name and in a file that imports the library too. A language's message
// counts through a call, a field, an embedding, an interface, a type parameter, a method expression, another package's function and the
// dot import, in a file for another platform, with a build tag or with ignore, and with English that is not constant. Each line with a
// "// want" mark yields what the mark wants, and no other line yields anything. Fails naming each line that yields something else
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
