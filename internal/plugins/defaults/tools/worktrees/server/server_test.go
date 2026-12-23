package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	worktreesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1/worktreesv1connect"
)

// TestRemoteCallerRefusedOnEveryWorktreeRPC verifies that a remote HTTP client with a non-empty peer address and no grant receives
// PermissionDenied from every read-only and mutating worktree RPC.
func TestRemoteCallerRefusedOnEveryWorktreeRPC(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	srv := server.New(cfg)
	Register(&srv.Registry, cfg, nil, nil, nil)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv.Services())
	web := httptest.NewServer(mux)
	defer web.Close()

	client := worktreesv1connect.NewWorktreeServiceClient(connect.NewClient(connecthttp.NewTransport(web.Client(), web.URL)))
	ctx := t.Context()
	treeReq := &worktreesv1.Tree{Path: dir, Branch: "main", Repo: dir}

	for name, call := range map[string]func() error{
		"Status": func() error { _, err := client.Status(ctx, &worktreesv1.StatusRequest{Directory: dir}); return err },
		"List":   func() error { _, err := client.List(ctx, &worktreesv1.ListRequest{Directory: dir}); return err },
		"Audit":  func() error { _, err := client.Audit(ctx, &worktreesv1.AuditRequest{Directory: dir}); return err },
		"Prune":  func() error { _, err := client.Prune(ctx, &worktreesv1.PruneRequest{Directory: dir}); return err },
		"Restore": func() error {
			_, err := client.Restore(ctx, &worktreesv1.RestoreRequest{Directory: dir, Name: "a"})
			return err
		},
		"Create": func() error { _, err := client.Create(ctx, &worktreesv1.CreateRequest{Directory: dir}); return err },
		"Enter":  func() error { _, err := client.Enter(ctx, &worktreesv1.EnterRequest{Tree: treeReq}); return err },
		"State":  func() error { _, err := client.State(ctx, &worktreesv1.StateRequest{Tree: treeReq}); return err },
		"Settle": func() error { _, err := client.Settle(ctx, &worktreesv1.SettleRequest{Tree: treeReq}); return err },
		"Recreate": func() error {
			_, err := client.Recreate(ctx, &worktreesv1.RecreateRequest{SessionId: "s1"})
			return err
		},
		"Open":   func() error { _, err := client.Open(ctx, &worktreesv1.OpenRequest{SessionId: "s1"}); return err },
		"Owned":  func() error { _, err := client.Owned(ctx, &worktreesv1.OwnedRequest{SessionId: "s1"}); return err },
		"Finish": func() error { _, err := client.Finish(ctx, &worktreesv1.FinishRequest{SessionId: "s1"}); return err },
	} {
		err := call()
		if err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("%s() err = %v, want PermissionDenied", name, err)
		}
	}
}
