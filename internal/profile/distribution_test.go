package profile

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// A plan or install that names no profile targets the manifest's own name, and allow is asked about that resolved name, so a caller that
// may act for some profiles only cannot reach another one by leaving the name empty. A refused install writes nothing.
func TestPlanAndInstallAskAllowAboutTheResolvedName(t *testing.T) {
	p, _, _ := profilesIn(t)
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, ManifestFile), []byte("name: research\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("This connection cannot act for that profile.")
	var asked []string
	allow := func(target string) error {
		asked = append(asked, target)
		return refused
	}
	if _, err := p.Plan(t.Context(), source, t.TempDir(), "", allow); !errors.Is(err, refused) {
		t.Fatalf("Plan with no name = %v, want the refusal", err)
	}
	if _, err := p.Install(t.Context(), source, " ", false, allow); !errors.Is(err, refused) {
		t.Fatalf("Install with a blank name = %v, want the refusal", err)
	}
	if _, err := p.Plan(t.Context(), source, t.TempDir(), "spare", allow); !errors.Is(err, refused) {
		t.Fatalf("Plan for spare = %v, want the refusal", err)
	}
	if want := []string{"research", "research", "spare"}; !slices.Equal(asked, want) {
		t.Fatalf("allow was asked about %q, want %q", asked, want)
	}
	if fsx.Exists(p.Dir("research")) {
		t.Fatalf("a refused install created %s", p.Dir("research"))
	}
	if _, err := p.Plan(t.Context(), source, t.TempDir(), "", func(string) error { return nil }); err != nil {
		t.Fatalf("Plan allowed for research = %v", err)
	}
}
