package kernel

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// TestTheHarnessRunsWithNoFrontend verifies that ComposeHeadless initializes config, validates section scopes, mounts services, and
// handles frontend callbacks and window launches without a frontend.
func TestTheHarnessRunsWithNoFrontend(t *testing.T) {
	root := t.TempDir()
	// Isolate the test from host user, desktop, icebath, and managed directories.
	for name, folder := range map[string]string{"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state", "AppData": "home/appdata",
		"LocalAppData": "home/localappdata", profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed"} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")
	ctx, end := context.WithCancel(t.Context())
	defer end()
	cfg := config.New(filepath.Join(root, "icebath"))
	made := ComposeHeadless(ctx, end, cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	// Verify that every global section uses a top-level global key.
	for _, section := range cfg.Sections() {
		if section.Global && !cfg.Global(section.Key) {
			t.Errorf("section %s is marked Global but stored per-profile", section.Key)
		}
	}
	// Headless servers still register app settings for remote windows.
	for _, key := range []string{appconfig.Style, appconfig.Keys, appconfig.Tracking, appconfig.Notify, appconfig.StartupWait,
		appconfig.RequestWait} {
		if _, _, ok := cfg.Setting(key); !ok {
			t.Errorf("headless composition missing setting %s", key)
		}
	}
	// Verify that server services are mounted.
	if made.Server.Services() == nil {
		t.Fatal("server services not mounted")
	}
	// Verify that frontend callbacks handle a nil frontend.
	if made.front != nil {
		t.Fatalf("headless composition has unexpected frontend %T", made.front)
	}
	made.router = &WarningRouter{notices: made.Server.Notices, mask: made.lg.Masked}
	made.shed(true)
	made.move(profile.Default)
	made.reached(func(reach *Reach) { reach.Profile = profile.Default })
	err := made.launchSession(ctx, client.InProcess(made.Server.Services, nil))
	if err == nil || !strings.Contains(err.Error(), "does not include the terminal app") || !strings.HasSuffix(err.Error(), ".") {
		t.Errorf("launchSession() with nil frontend = %v, want error mentioning missing terminal app", err)
	}
	if err := made.Stop(); err != nil {
		t.Errorf("Stop() failed: %v", err)
	}
}
