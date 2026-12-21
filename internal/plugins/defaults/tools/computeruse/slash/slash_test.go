package slash

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/packages"
	cuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/drivers"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// TestComputerReportsTheSelectedDriver checks that /computer answers about the driver the profile selected. A profile that selected a
// driver an extension brings is told about that driver, here that it is not installed, and never about the built-in cua-driver, whose
// checks do not apply to it.
func TestComputerReportsTheSelectedDriver(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	pm := packages.New(cfg)
	host := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, pm, &sessions.Registry{})
	driver := cua.New(tm, pm, nil)
	catalog := drivers.Register(&host.Registry, driver)
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	cuconfig.Register(cfg, catalog.Options)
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
		host.Close()
		tm.Close()
		cfg.Close()
	})
	if err := cfg.Set(cuconfig.Backend, "acme-desktop"); err != nil {
		t.Fatal(err)
	}
	c := commands{driver: driver, catalog: catalog}
	said, err := c.computer(t.Context(), cfg, &slash.Call{Config: cfg}, "")
	if err != nil {
		t.Fatalf("computer() failed: %v", err)
	}
	if !strings.Contains(said, `"acme-desktop" is not installed`) || strings.Contains(said, "computer use program") ||
		strings.Contains(said, "not available on") {
		t.Fatalf("computer() = %q, want the selected driver acme-desktop reported as not installed and nothing about cua-driver", said)
	}
}
