package tools

import (
	"testing"

	packagesconfig "github.com/lotekrelay/icebath/v2/internal/packages/config"
	lspconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/config"
)

// TestDownloadWhenNeededHoldsTheInstallBack verifies auto-install respects the LazyInstalls setting.
func TestDownloadWhenNeededHoldsTheInstallBack(t *testing.T) {
	m, cfg, _ := managed(t, "")
	srv := m.service(cfg).serverFor("main.go")
	if srv == nil || !automatic(srv) {
		t.Fatalf("server for a Go file = %+v, want auto-installable server", srv)
	}
	tool := installer(recipes()[recipeKey(srv.id)].strategy)
	for _, c := range []struct {
		auto, lazy bool
		installs   bool
		advice     string
	}{
		{true, true, true, "icebath installs it the first time a file needs it."},
		{true, false, false, "icebath installs it with " + tool + " when you run /lsp install " + srv.id + ", since " +
			packagesconfig.LazyInstalls + " is off."},
		{false, true, false, "icebath installs it with " + tool + "."},
	} {
		if err := cfg.Set(lspconfig.InstallWhenNeeded, c.auto); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Set(packagesconfig.LazyInstalls, c.lazy); err != nil {
			t.Fatal(err)
		}
		s := m.service(cfg)
		if got := s.installs(); got != c.installs {
			t.Errorf("with Autoinstall=%v and LazyInstalls=%v, installs() = %v, want %v", c.auto, c.lazy, got, c.installs)
		}
		if got := s.advice(srv); got != c.advice {
			t.Errorf("with Autoinstall=%v and LazyInstalls=%v, advice = %q, want %q", c.auto, c.lazy, got, c.advice)
		}
	}
}
