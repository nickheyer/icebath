package server

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	localconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/config"
	localterminal "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/local/terminal"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	workspacev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/workspace/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestGuardedSeesDoubledSeparators verifies that a guarded file stays guarded when a joined path doubles or trails a separator, as
// renaming through a folder linked to the root once produced.
func TestGuardedSeesDoubledSeparators(t *testing.T) {
	for p, want := range map[string]bool{"//etc/sudoers": true, "/etc//sudoers.d/extra": true, "/home/user-a//.bashrc": true,
		"/etc/sudoers/": true, "/home/user-a/notes.txt": false} {
		if got := guarded(p, "/home/user-a/"); got != want {
			t.Errorf("guarded(%q) = %v, want %v", p, got, want)
		}
	}
}

type fixedStore struct {
	sessions.Store
	session *sessionsv1.Session
}

func (f *fixedStore) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": f}
}

func (f *fixedStore) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	if f.session != nil && f.session.GetId() == id {
		return f.session, nil
	}
	return nil, sessions.ErrNotFound
}

func makeSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks require elevated privileges on Windows: " + err.Error())
		}
		t.Fatal(err)
	}
}

// TestRenameAllowsExternalSymlinkTargetsButBlocksLinkedParents verifies that renaming a folder containing a symlink pointing outside
// the workspace succeeds for a confined caller, while renaming under a parent symlink pointing outside the workspace is refused.
func TestRenameAllowsExternalSymlinkTargetsButBlocksLinkedParents(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv(config.ManagedDirEnv, filepath.Join(root, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")

	wsDir := filepath.Join(root, "workspace")
	outsideDir := filepath.Join(root, "outside")
	if err := os.MkdirAll(filepath.Join(wsDir, "venv", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(outsideDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	extTarget := filepath.Join(outsideDir, "python3")
	if err := os.WriteFile(extTarget, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	makeSymlink(t, extTarget, filepath.Join(wsDir, "venv", "bin", "python"))
	makeSymlink(t, outsideDir, filepath.Join(wsDir, "linked"))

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
	// Omit any local grant or in-process mark so the caller is confined to the session workspace.
	remoteCtx := context.Background()

	resp, err := svc.Rename(remoteCtx, &workspacev1.RenameRequest{
		Scope: &workspacev1.Scope{SessionId: "s1"},
		Path:  filepath.Join(wsDir, "venv"),
		Name:  "venv2",
	})
	if err != nil {
		t.Fatalf("Rename(folder with external symlink) failed: %v", err)
	}
	if want := filepath.Join(wsDir, "venv2"); resp.GetPath() != want {
		t.Fatalf("Rename() path = %q, want %q", resp.GetPath(), want)
	}

	_, err = svc.Rename(remoteCtx, &workspacev1.RenameRequest{
		Scope: &workspacev1.Scope{SessionId: "s1"},
		Path:  filepath.Join(wsDir, "linked", "sub"),
		Name:  "sub2",
	})
	if err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("Rename(under linked outside parent) err = %v, want PermissionDenied", err)
	}
}

// TestHostResolveDanglingRelativeLinkAndLoop verifies that hostPlace.resolve resolves a dangling relative symlink under a symlinked
// parent to the physical target and returns an empty path on a dangling symlink loop.
func TestHostResolveDanglingRelativeLinkAndLoop(t *testing.T) {
	wsDir := t.TempDir()
	realWS := fsx.Resolved(wsDir)
	sub := filepath.Join(wsDir, "real", "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	makeSymlink(t, sub, filepath.Join(wsDir, "dir"))
	makeSymlink(t, filepath.Join("..", "target"), filepath.Join(sub, "new"))

	h := &hostPlace{dir: wsDir}
	got := h.resolve(t.Context(), filepath.Join(wsDir, "dir", "new"))
	want := filepath.Join(realWS, "real", "target")
	if got != want {
		t.Fatalf("resolve(dangling relative under symlinked parent) = %q, want %q", got, want)
	}

	makeSymlink(t, "b", filepath.Join(wsDir, "a"))
	makeSymlink(t, "a", filepath.Join(wsDir, "b"))
	if looped := h.resolve(t.Context(), filepath.Join(wsDir, "a")); looped != "" {
		t.Fatalf("resolve(dangling symlink loop) = %q, want empty", looped)
	}
}

// TestFailuresCarryTheStatusClientsBranchOn verifies the Connect status each workspace failure code reaches a client with, and that a
// code outside the set reads as unavailable.
func TestFailuresCarryTheStatusClientsBranchOn(t *testing.T) {
	for code, want := range map[string]connect.Code{codeMissing: connect.CodeNotFound, codeNotFolder: connect.CodeInvalidArgument,
		codeNotFile: connect.CodeInvalidArgument, codeDenied: connect.CodePermissionDenied, codeTooBig: connect.CodeResourceExhausted,
		codeInvalid: connect.CodeInvalidArgument, codeTaken: connect.CodeAlreadyExists, codeUnsupported: connect.CodeFailedPrecondition,
		codeBroken: connect.CodeUnavailable, "EUNKNOWN": connect.CodeUnavailable} {
		if got := connect.CodeOf(failed(failure(code, "The operation failed."))); got != want {
			t.Errorf("failure code %s reached the client as %v, want %v", code, got, want)
		}
	}
}
