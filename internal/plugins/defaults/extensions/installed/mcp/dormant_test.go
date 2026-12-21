package mcp

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	"github.com/nickheyer/icebath/v2/internal/mcp"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

var _ mcp.Sleeper = servers{}

// TestDormantNamesTheServersOfExtensionsThatAreNotActive verifies that the MCP servers an installed extension brings are dormant while
// the extension is turned off or cannot load, and are not while it is active, when Catalog sets them up: their tools come back under
// their names once the extension is active, so /doctor must not take those names for mistakes in the meantime.
func TestDormantNamesTheServersOfExtensionsThatAreNotActive(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	host := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, packages.New(cfg), &sessions.Registry{})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		tm.Close()
		cfg.Close()
	})
	install := func(name, manifest string) {
		folder := filepath.Join(extensions.Folder(cfg), name)
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, extensions.ManifestFile), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	registry := &mcp.Registry{}
	registry.Register(servers{host: host})
	if got := registry.Dormant(cfg); len(got) > 0 {
		t.Errorf("Dormant() with no extension = %v, want none", got)
	}
	install("notes-kit", "name: notes-kit\ntitle: Notes Kit\nversion: 1.0.0\nservers:\n  notes:\n    command: run-notes\n")
	install("later-kit", "name: later-kit\ntitle: Later Kit\nversion: 1.0.0\nicebath: 999.0.0\nservers:\n  later:\n    command: run-later\n")
	if err := cfg.Set(extensionsconfig.Of("notes-kit", extensionsconfig.Enabled), true); err != nil {
		t.Fatal(err)
	}
	if got := registry.Dormant(cfg); !slices.Equal(got, []string{"later"}) {
		t.Errorf("Dormant() with notes-kit active and later-kit needing a newer icebath = %v, want [later]", got)
	}
	if err := cfg.Set(extensionsconfig.Of("notes-kit", extensionsconfig.Enabled), false); err != nil {
		t.Fatal(err)
	}
	if got := registry.Dormant(cfg); !slices.Contains(got, "notes") || !slices.Contains(got, "later") {
		t.Errorf("Dormant() with notes-kit turned off = %v, want notes and later", got)
	}
	// Safe mode sets up no extension's server, so every one is dormant, an active extension's included.
	if err := cfg.Set(extensionsconfig.Of("notes-kit", extensionsconfig.Enabled), true); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(launchconfig.SafeMode, true); err != nil {
		t.Fatal(err)
	}
	if got := registry.Dormant(cfg); !slices.Contains(got, "notes") || !slices.Contains(got, "later") {
		t.Errorf("Dormant() in safe mode = %v, want notes and later", got)
	}
	if registry.Dormant(nil) != nil {
		t.Error("Dormant(nil) names servers, want none")
	}
}
