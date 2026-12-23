package server

import (
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	lspconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	lsptools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/tools"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	lspv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lsp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lsp/v1/lspv1connect"
)

// sentOnce verifies that a request sent twice with the same request ID takes effect once and gets the first answer the second time, and
// that the same request with another request ID, and with none, takes effect again. undo puts back what a request that took effect
// changed, and effects tells whether the change the requests make is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), effects func() int, undo func()) {
	t.Helper()
	before := effects()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if effects() == before {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	held := effects()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if effects() != held {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		held := effects()
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if effects() == held {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// TestLanguageServerRequestsSentAgainTakeEffectOnce verifies that Stop, Trust, Remove and Add sent again with the request ID of an
// earlier request answer as that request did without stopping, trusting, removing or adding again, and do it again under another
// request ID or none.
func TestLanguageServerRequestsSentAgainTakeEffectOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	lspconfig.Register(cfg)
	tm := terminal.New(cfg, hooks.New(cfg))
	manager := lsptools.Register(cfg, &tools.Registry{}, &profile.Registry{}, &sessions.Registry{}, &worktrees.Registry{}, tm,
		packages.New(cfg))
	srv := server.New(cfg)
	Register(&srv.Registry, cfg, manager)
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
		manager.Close()
		tm.Close()
		cfg.Close()
	})
	// A project folder nothing trusts, holding a file only the custom server checks.
	project := filepath.Join(dir, "project")
	if err := os.MkdirAll(filepath.Join(project, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(project, "main.fk")
	if err := os.WriteFile(file, []byte("main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := manager.Add(cfg, "fake-ls", "fake-ls --stdio", ".fk"); err != nil {
		t.Fatal(err)
	}
	// Asking whether the file is checked records that the custom server skipped the untrusted folder, without starting it.
	skipped := func() {
		if manager.Checks(cfg, file) {
			t.Fatal("the custom server checks a file in a folder nothing trusts")
		}
	}
	untrusted := func() int {
		report, err := manager.Report(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return len(report.Untrusted)
	}
	rpc := lspv1connect.NewLspServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
	ctx := t.Context()

	// Stopping drops the profile's language servers with what they skipped, which the next check records again.
	skipped()
	sentOnce(t, "Stop", func(id string) (*lspv1.StopResponse, error) {
		return rpc.Stop(ctx, &lspv1.StopRequest{RequestId: id})
	}, func() int {
		if untrusted() == 0 {
			return 1
		}
		return 0
	}, skipped)

	trusted := func() int {
		folders, _ := tools.TrustedFolders(cfg)
		return len(folders)
	}
	sentOnce(t, "Trust", func(id string) (*lspv1.TrustResponse, error) {
		return rpc.Trust(ctx, &lspv1.TrustRequest{RequestId: id})
	}, trusted, func() {
		if err := cfg.Set(toolsconfig.TrustedWorkspaces, []string{}); err != nil {
			t.Fatal(err)
		}
		skipped()
	})

	present := func(name string) bool { return cfg.Stored(lspconfig.Servers+"."+name) != nil }
	sentOnce(t, "Remove", func(id string) (*lspv1.RemoveResponse, error) {
		return rpc.Remove(ctx, &lspv1.RemoveRequest{Server: "fake-ls", RequestId: id})
	}, func() int {
		if present("fake-ls") {
			return 0
		}
		return 1
	}, func() {
		if err := manager.Add(cfg, "fake-ls", "fake-ls --stdio", ".fk"); err != nil {
			t.Fatal(err)
		}
	})
	sentOnce(t, "Add", func(id string) (*lspv1.AddResponse, error) {
		return rpc.Add(ctx, &lspv1.AddRequest{Name: "other-ls", Command: "other-ls --stdio", Types: ".ot", RequestId: id})
	}, func() int {
		if present("other-ls") {
			return 1
		}
		return 0
	}, func() {
		if err := manager.Remove(cfg, "other-ls"); err != nil {
			t.Fatal(err)
		}
	})
}
