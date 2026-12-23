package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	localconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/config"
	localterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/terminal"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	workspacev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/workspace/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestRenameSentAgainRenamesOnce verifies that Rename sent again with the request ID of an earlier request answers with the path that
// request gave, without renaming anything again, and that another request ID, or none, renames again.
func TestRenameSentAgainRenamesOnce(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv(config.ManagedDirEnv, filepath.Join(root, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	wsDir := filepath.Join(root, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	before, after := filepath.Join(wsDir, "notes.txt"), filepath.Join(wsDir, "renamed.txt")
	if err := os.WriteFile(before, []byte("notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(filepath.Join(root, "icebath"))
	stores := sessions.New(cfg, nil)
	stores.Register(&fixedStore{session: &sessionsv1.Session{Id: "s1", Profile: "default", Directory: wsDir}})
	host := terminal.New(cfg, nil)
	pm := packages.New(cfg)
	skillset := skills.New(cfg, &tools.Registry{}, pm, nil)
	localconfig.Register(cfg)
	localterminal.Register(&host.Registry, &skillset.Registry, pm)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = host.Close()
		cfg.Close()
	})
	svc := &service{config: cfg, sessions: &stores.Registry, terminal: host, guards: &tools.Registry{}, known: map[string]*facts{}}
	rename := func(id string) (*workspacev1.RenameResponse, error) {
		return svc.Rename(context.Background(), &workspacev1.RenameRequest{Scope: &workspacev1.Scope{SessionId: "s1"}, Path: before,
			Name: "renamed.txt", RequestId: id})
	}
	renamed := func() bool {
		_, err := os.Stat(after)
		return err == nil
	}
	back := func() {
		if err := os.Rename(after, before); err != nil {
			t.Fatal(err)
		}
	}
	first, err := rename("request-a")
	if err != nil || !renamed() {
		t.Fatalf("the first rename = %v, %v, want notes.txt renamed", first, err)
	}
	back()
	again, err := rename("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("the rename sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	if renamed() {
		t.Fatal("the rename sent again with its request ID renamed notes.txt again")
	}
	for _, id := range []string{"request-b", ""} {
		if _, err := rename(id); err != nil || !renamed() {
			t.Fatalf("the rename with request ID %q = %v, want notes.txt renamed again", id, err)
		}
		back()
	}
}
