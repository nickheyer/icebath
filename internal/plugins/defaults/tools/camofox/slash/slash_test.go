package slash

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	camofoxconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/camofox/config"
	camofoxtools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/camofox/tools"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestCamofoxSetsUpTheServer checks that /camofox saves the address of the Camofox server through what CamofoxService.Setup runs and
// says whether the server answers there, and answers a verb it does not have with its usage.
func TestCamofoxSetsUpTheServer(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(camofoxconfig.URLEnv, "")
	t.Setenv(camofoxconfig.APIKeyEnv, "")
	cfg := config.New(dir)
	host := browser.New(cfg, nil)
	camofoxconfig.Register(cfg)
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
	c := commands{camofox: camofoxtools.Register(&tools.Registry{}, &sessions.Registry{}, &host.Registry, cfg)}
	// A port nothing listens on once the listener closes, so the saved server does not answer.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := "http://" + listener.Addr().String()
	listener.Close()
	run := func(argument string) string {
		t.Helper()
		said, err := c.run(t.Context(), &slash.Call{Config: cfg, Argument: argument})
		if err != nil {
			t.Fatalf("/camofox %s failed: %v", argument, err)
		}
		return said
	}
	if said := run("setup " + address); !strings.Contains(said, "The Camofox server is at "+address+".") ||
		!strings.Contains(said, "It does not answer.") || cfg.GetString(camofoxconfig.URL) != address {
		t.Errorf("/camofox setup %s = %q, saved %q, want the address saved and the server not answering", address, said,
			cfg.GetString(camofoxconfig.URL))
	}
	if said := run("bake bread"); !strings.Contains(said, "/camofox usage:") {
		t.Errorf("/camofox bake bread = %q, want the usage", said)
	}
}
