package kernelapp

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/kernel"
	"github.com/nickheyer/icebath/v2/internal/profile"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// TestTheTerminalAppAttaches verifies that the terminal app attaches to a headless program, registers all facets, builds screens cleanly,
// implements all optional kernel interfaces, and closes without error.
func TestTheTerminalAppAttaches(t *testing.T) {
	root := t.TempDir()
	// Isolate the test from host user, desktop, icebath, and managed directories.
	for name, folder := range map[string]string{"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state", "AppData": "home/appdata",
		"LocalAppData": "home/localappdata", profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed"} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")
	// Force a dumb terminal so screen construction does not allocate shared memory.
	t.Setenv("TERM", "dumb")
	ctx, end := context.WithCancel(t.Context())
	defer end()
	cfg := config.New(filepath.Join(root, "icebath"))
	prog := kernel.ComposeHeadless(ctx, end, cfg)
	front := New(prog)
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
	var attached kernel.Frontend = front
	_, seated := attached.(kernel.Seated)
	_, reacher := attached.(kernel.Reacher)
	_, sayer := attached.(kernel.Sayer)
	_, shedder := attached.(kernel.Shedder)
	_, mover := attached.(kernel.Mover)
	_, speaker := attached.(kernel.Speaker)
	if !seated || !reacher || !sayer || !shedder || !mover || !speaker {
		t.Errorf("terminal app missing kernel interface: seated %v, reacher %v, sayer %v, shedder %v, mover %v, speaker %v", seated,
			reacher, sayer, shedder, mover, speaker)
	}
	// Build screens against the in-process server without a terminal, seeding the active profile as App.Run does.
	screens := front.app.Screens(client.InProcess(prog.Server.Services, nil))
	if _, err := tui.New(ctx, screens, tui.Options{Settings: map[string]string{profileconfig.Active: strconv.Quote(profile.Default)}}); err != nil {
		t.Errorf("tui.New() failed: %v", err)
	}
	if err := front.app.Close(); err != nil {
		t.Errorf("app.Close() failed: %v", err)
	}
	if err := prog.Stop(); err != nil {
		t.Errorf("prog.Stop() failed: %v", err)
	}
}
