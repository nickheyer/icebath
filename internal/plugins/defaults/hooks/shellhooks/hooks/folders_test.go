package hooks

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/folders"
)

// folderOf writes a hook folder named name with a HOOK.yaml and its script into the profile of cfg.
func folderOf(t *testing.T, cfg *config.Config, name string) {
	t.Helper()
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), folders.Root, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, folders.Manifest), []byte("name: Notifier\nevents: [agent:start]\ncommand: ./notify.sh\n"),
		0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notify.sh"), []byte("#!/bin/sh\ncat >/dev/null\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestAFolderApprovalHoldsInMemoryWhenTheAllowlistCannotBeWritten verifies that AllowFolder reports an approval the allowlist could
// not keep and holds it in memory, so the folder runs and stops waiting for approval, and that RevokeFolder takes it back.
func TestAFolderApprovalHoldsInMemoryWhenTheAllowlistCannotBeWritten(t *testing.T) {
	r, cfg, _ := managed(t, "")
	t.Cleanup(func() {
		_ = r.Close()
		cfg.Close()
	})
	folderOf(t, cfg, "notify")
	if f, ok := r.Folder(cfg, "notify"); !ok || !f.Pending() || f.Approval() != ApprovalNotAllowed {
		t.Fatalf("Folder(notify) = %+v, %v, want it waiting for approval", f, ok)
	}
	unwritable(t, cfg)
	saved, err := r.AllowFolder(cfg, "notify")
	if err != nil || saved {
		t.Fatalf("AllowFolder on an unwritable allowlist = %v, %v, want held in memory", saved, err)
	}
	f, _ := r.Folder(cfg, "notify")
	if !f.Allowed || !f.Runs() || f.Pending() || f.Approval() != ApprovalAllowed {
		t.Fatalf("Folder(notify) after an approval held in memory = %+v, want it allowed", f)
	}
	if was, err := r.RevokeFolder(cfg, "notify"); err != nil || !was {
		t.Fatalf("RevokeFolder of an approval held in memory = %v, %v, want it revoked", was, err)
	}
	if f, _ := r.Folder(cfg, "notify"); f.Allowed || !f.Pending() {
		t.Fatalf("Folder(notify) after revoking = %+v, want it waiting for approval again", f)
	}
	count, unsaved, err := r.Accepted(t.Context(), cfg)
	if err != nil || count != 1 || !unsaved {
		t.Fatalf("Accepted = %d, %v, %v, want the folder approved and held in memory", count, unsaved, err)
	}
	if f, _ := r.Folder(cfg, "notify"); !f.Runs() {
		t.Fatalf("Folder(notify) after Accepted = %+v, want it running", f)
	}
}
