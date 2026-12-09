package kernelapp

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/kernel"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// The terminal app attaches to a headless composition the way the process attaches it, over the test's own temporary folders, and
// nothing is started. Every app facet registers into its host, so a registry that panics on a bad registration fails here. The window is
// then built from the registered screens with no terminal, so a key the keymap can't read or a place it can't add fails here too. The
// adapter offers every ability the kernel looks for, and the screens and the hosts close without an error
func TestTheTerminalAppAttaches(t *testing.T) {
	root := t.TempDir()
	// The test reads and writes nothing that belongs to the user who runs it: not their home, their desktop folders, their icebath
	// folder or the administrator's folder
	for name, folder := range map[string]string{"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state", "AppData": "home/appdata",
		"LocalAppData": "home/localappdata", profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed"} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")
	// The window is built for a terminal that can't draw pictures, whichever terminal runs the tests, so the test never touches this
	// computer's shared memory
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
	// A key's scope comes from its first name, which a fixed top section settles when it registers. A section that claims the
	// every-profile scope without being such a section would be kept per profile without any warning
	for _, section := range cfg.Sections() {
		if section.Global && !cfg.Global(section.Key) {
			t.Errorf("section %s says it is kept once for every profile, and each profile keeps it", section.Key)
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
		t.Errorf("the terminal app lacks a kernel ability: seated %v, reacher %v, sayer %v, shedder %v, mover %v, speaker %v", seated,
			reacher, sayer, shedder, mover, speaker)
	}
	// The screens a window on this process's own server gets, readied in the keymap the way the app readies them, with no terminal
	screens := front.app.Screens(client.InProcess(prog.Server.Services, nil))
	if _, err := tui.New(ctx, screens, tui.Options{}); err != nil {
		t.Errorf("the registered screens do not build a window: %v", err)
	}
	if err := front.app.Close(); err != nil {
		t.Errorf("the screens did not close cleanly: %v", err)
	}
	if err := prog.Stop(); err != nil {
		t.Errorf("an icebath that never started did not close cleanly: %v", err)
	}
}
