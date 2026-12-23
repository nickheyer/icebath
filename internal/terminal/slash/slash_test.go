package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// places offers a backend that runs commands here and one that runs them in a container.
type places struct{}

func (places) Backends() []terminal.Backend {
	return []terminal.Backend{{Name: "here", Title: "Here"}, {Name: "box", Title: "Box", Container: true, Home: "/root/.icebath"}}
}

// TestASenderWhoMayNotLowerAProtectionDoesNotSwitchWhereCommandsRun verifies that /sandbox use <place> and /sandbox <place> leave the
// command environment as it is for a caller who may not lower a protection (tools.GuardOf), such as a client icebath cannot verify on
// one of icebath's own surfaces, while the person at an icebath window switches it.
func TestASenderWhoMayNotLowerAProtectionDoesNotSwitchWhereCommandsRun(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("TERMINAL_ENV", "")
	os.Unsetenv("TERMINAL_ENV")
	cfg := config.New(dir)
	host := terminal.New(cfg, hooks.New(cfg))
	host.Register(places{})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	settings := cfg.In("default")
	if err := settings.Set(terminalconfig.Backend, "here"); err != nil {
		t.Fatal(err)
	}
	c := commands{terminal: host}
	const unproven = "icebath cannot verify that you started this client."
	guarded := tools.WithGuard(context.Background(), unproven)
	for _, argument := range []string{"use box", "box", "USE box"} {
		said, err := c.sandbox(guarded, &slash.Call{Platform: "tui", Config: settings, Cwd: dir, Argument: argument})
		if err == nil || !strings.Contains(err.Error(), "Cannot switch command environments here.") || !strings.Contains(err.Error(), unproven) {
			t.Errorf("/sandbox %s from a client icebath cannot verify = %q, %v, want it refused with the guard", argument, said, err)
		}
		if got := settings.GetString(terminalconfig.Backend); got != "here" {
			t.Fatalf("/sandbox %s from a client icebath cannot verify switched the environment to %q", argument, got)
		}
	}
	if said, err := c.sandbox(guarded, &slash.Call{Platform: "tui", Config: settings, Cwd: dir, Argument: "list"}); err != nil ||
		!strings.Contains(said, "Box (box)") {
		t.Errorf("/sandbox list from a client icebath cannot verify = %q, %v, want the environments listed", said, err)
	}
	if said, err := c.sandbox(context.Background(), &slash.Call{Platform: "tui", Config: settings, Cwd: dir, Argument: "use box"}); err != nil {
		t.Fatalf("/sandbox use box at an icebath window = %q, %v, want the environment switched", said, err)
	}
	if got := settings.GetString(terminalconfig.Backend); got != "box" {
		t.Fatalf("/sandbox use box at an icebath window left the environment at %q", got)
	}
}
