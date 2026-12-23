package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewaysetup "github.com/lotekrelay/icebath/v2/internal/gateway/setup"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	setupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1"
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

// TestInstallSentAgainTurnsTheAppOnOnce verifies that ChatAppsService.Install sent again with the request ID of an earlier request
// answers as that request did without turning the chat app's extension on again, and turns it on again under another request ID or none.
func TestInstallSentAgainTurnsTheAppOnOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	events := hooks.New(cfg)
	tm := terminal.New(cfg, events)
	pk := packages.New(cfg)
	ex := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, pk, &sessions.Registry{})
	engine := access.New(cfg)
	gw := gateway.New(cfg, nil, &sessions.Registry{}, &tools.Registry{}, engine, tm, events, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ex.Close()
		tm.Close()
		cfg.Close()
	})
	// A catalog address nothing answers keeps the install offline: an extension already installed needs no catalog.
	if err := cfg.Set(extensionsconfig.CatalogURL, "https://127.0.0.1:1/catalog.json"); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(extensions.Folder(cfg), "relay")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, extensions.ManifestFile), []byte("name: relay\ntitle: Relay\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	svc := &service{config: cfg, apps: gatewaysetup.NewApps(gw, engine, ex, pk), extensions: ex, gateway: gw}
	enabled := extensionsconfig.Of("relay", extensionsconfig.Enabled)
	on := func() int {
		if extensions.On(cfg, "relay") {
			return 1
		}
		return 0
	}
	sentOnce(t, "Install", func(id string) (*setupv1.InstallAppResponse, error) {
		return svc.Install(context.Background(), &setupv1.InstallAppRequest{Name: "relay", RequestId: id})
	}, on, func() {
		if err := cfg.Set(enabled, false); err != nil {
			t.Fatal(err)
		}
	})
}
