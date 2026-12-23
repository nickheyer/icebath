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
	lspv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lsp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/lsp/v1/lspv1connect"
)

// TestRemoteCallerRefusedOnMutatingLspRPCs verifies that a remote HTTP client with a non-empty peer address and no grant receives
// PermissionDenied from every mutating language server RPC.
func TestRemoteCallerRefusedOnMutatingLspRPCs(t *testing.T) {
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
	Register(&srv.Registry, cfg, nil)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv.Services())
	web := httptest.NewServer(mux)
	defer web.Close()

	client := lspv1connect.NewLspServiceClient(connect.NewClient(connecthttp.NewTransport(web.Client(), web.URL)))
	ctx := t.Context()

	for name, call := range map[string]func() error{
		"Install": func() error {
			stream, err := client.Install(ctx, &lspv1.InstallRequest{Server: "gopls"})
			if err != nil {
				return err
			}
			defer stream.Close()
			_, err = stream.Receive()
			return err
		},
		"Add": func() error {
			_, err := client.Add(ctx, &lspv1.AddRequest{Name: "custom", Command: "true"})
			return err
		},
		"Turn":   func() error { _, err := client.Turn(ctx, &lspv1.TurnRequest{Server: "gopls", On: true}); return err },
		"Remove": func() error { _, err := client.Remove(ctx, &lspv1.RemoveRequest{Server: "custom"}); return err },
		"Trust":  func() error { _, err := client.Trust(ctx, &lspv1.TrustRequest{}); return err },
		"Stop":   func() error { _, err := client.Stop(ctx, &lspv1.StopRequest{}); return err },
	} {
		err := call()
		if err == nil || connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("%s() err = %v, want PermissionDenied", name, err)
		}
	}
}
