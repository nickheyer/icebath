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

// A headless composition is complete with no frontend. It composes over its own temporary folders the way the process does, loads the
// settings, checks that every section keeps the scope it declares, knows the terminal app's settings, mounts every service, answers a
// window launch with a full sentence about the missing terminal app, and closes without an error
func TestTheHarnessRunsWithNoFrontend(t *testing.T) {
	root := t.TempDir()
	// The test reads and writes nothing that belongs to the user who runs it: not their home, their desktop folders, their icebath
	// folder or the administrator's folder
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
	// A key's scope comes from its first name, which a fixed top section settles when it registers. A section that claims the
	// every-profile scope without being such a section would be kept per profile without any warning
	for _, section := range cfg.Sections() {
		if section.Global && !cfg.Global(section.Key) {
			t.Errorf("section %s says it is kept once for every profile, and each profile keeps it", section.Key)
		}
	}
	// A server with no terminal app still stores the terminal app's settings for a remote window
	for _, key := range []string{appconfig.Style, appconfig.Keys, appconfig.Tracking, appconfig.Notify, appconfig.StartupWait,
		appconfig.RequestWait} {
		if _, _, ok := cfg.Setting(key); !ok {
			t.Errorf("the headless composition does not know the setting %s", key)
		}
	}
	// Every registered service mounts on the server
	if made.Server.Services() == nil {
		t.Fatal("the server did not mount its services")
	}
	// Every path that would reach a frontend accepts a run with no frontend
	if made.front != nil {
		t.Fatalf("a headless composition has the frontend %T attached", made.front)
	}
	made.router = &WarningRouter{notices: made.Server.Notices, mask: made.lg.Masked}
	made.shed(true)
	made.move(profile.Default)
	made.reached(func(reach *Reach) { reach.Profile = profile.Default })
	err := made.launchSession(ctx, client.InProcess(made.Server.Services, nil))
	if err == nil || !strings.Contains(err.Error(), "has no terminal app") || !strings.HasSuffix(err.Error(), ".") {
		t.Errorf("a window launch with no frontend said %v, want a full sentence about the missing terminal app", err)
	}
	if err := made.Stop(); err != nil {
		t.Errorf("a headless icebath that never started did not close cleanly: %v", err)
	}
}
