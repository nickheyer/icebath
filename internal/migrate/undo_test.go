package migrate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Verify partial Undo failure preserves undone status as Done, clears Landed on succeeded items,
// retains the import folder, and marks Undone on a retry once the failing item succeeds.
func TestPartialUndoPreservesRetryability(t *testing.T) {
	cfg := testMigrateConfig(t)
	m := New(cfg, nil, nil)

	failSecond := true
	undoneCalls := []string{}
	m.Register(Landers{{
		Kind: Setting{}.Kind(),
		Undo: func(_ context.Context, _ *config.Config, landed Landed, _ Earlier) (string, error) {
			undoneCalls = append(undoneCalls, landed.Said)
			if landed.Said == "second" && failSecond {
				return "", errors.New("temporary write error")
			}
			return "reverted " + landed.Said, nil
		},
	}})

	impID := "20261213-010000-sample"
	folder := Folder(cfg, impID)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, reportName), []byte("# report\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := Record{
		Version: recordVersion,
		Imports: []Import{{
			ID:     impID,
			Source: "sample",
			Title:  "Sample",
			Place:  "/tmp/sample",
			At:     time.Now().UTC(),
			State:  Done,
			Things: map[string]Held{
				"setting/first":  {Kind: Setting{}.Kind(), Title: "First", Turn: 1, Landed: &Landed{Said: "first"}},
				"setting/second": {Kind: Setting{}.Kind(), Title: "Second", Turn: 2, Landed: &Landed{Said: "second"}},
			},
		}},
	}
	if err := write(cfg, rec); err != nil {
		t.Fatal(err)
	}

	res, err := m.Undo(t.Context(), cfg, "sample", "", impID, nil)
	if err != nil {
		t.Fatalf("first Undo returned unexpected fatal error: %v", err)
	}
	if res.Failed != 1 {
		t.Fatalf("first Undo Failed = %d, want 1", res.Failed)
	}
	stored, err := Read(cfg)
	if err != nil {
		t.Fatal(err)
	}
	imp, ok := stored.Import(impID)
	if !ok || imp.State == Undone {
		t.Fatalf("import state after partial undo = %q, want %q", imp.State, Done)
	}
	if imp.Things["setting/first"].Landed != nil {
		t.Fatal("succeeded item setting/first kept non-nil Landed")
	}
	if imp.Things["setting/second"].Landed == nil {
		t.Fatal("failed item setting/second lost its Landed record")
	}
	if _, err := os.Stat(folder); err != nil {
		t.Fatalf("import folder removed despite partial failure: %v", err)
	}

	// Retry after resolving the failure: only setting/second should run, and the import then transitions to Undone.
	failSecond = false
	undoneCalls = nil
	res, err = m.Undo(t.Context(), cfg, "sample", "", impID, nil)
	if err != nil || res.Failed != 0 {
		t.Fatalf("retry Undo = (%+v, %v), want 0 failures", res, err)
	}
	if !slices.Equal(undoneCalls, []string{"second"}) {
		t.Fatalf("retry Undo called %v, want [second]", undoneCalls)
	}
	stored, err = Read(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if imp, _ = stored.Import(impID); imp.State != Undone {
		t.Fatalf("import state after retry = %q, want %q", imp.State, Undone)
	}
}
