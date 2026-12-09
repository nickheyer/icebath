package tools

import (
	"testing"

	packagesconfig "github.com/nickheyer/icebath/v2/internal/packages/config"
	lspconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/config"
)

// With Autoinstall on, a missing server icebath knows how to install is installed the first time a file needs it only while Download when
// needed of /programs is on too, which holds back every download no user asked for. With that off the server's line says it is installed
// when the user asks, and with Autoinstall off it names the tool that installs it
func TestDownloadWhenNeededHoldsTheInstallBack(t *testing.T) {
	m, cfg, _ := managed(t, "")
	srv := m.service(cfg).serverFor("main.go")
	if srv == nil || !automatic(srv) {
		t.Fatalf("the server of a Go file is %+v, want one icebath installs", srv)
	}
	tool := installers[recipes[recipeKey(srv.id)].strategy]
	for _, c := range []struct {
		auto, lazy bool
		installs   bool
		advice     string
	}{
		{true, true, true, "icebath installs it the first time a file needs it."},
		{true, false, false, "icebath installs it with " + tool + " when you ask, since Download when needed is off in /programs."},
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
			t.Errorf("with Autoinstall %v and Download when needed %v, a missing server is installed by itself: %v", c.auto, c.lazy, got)
		}
		if got := s.advice(srv); got != c.advice {
			t.Errorf("with Autoinstall %v and Download when needed %v, the server's line says %q, want %q", c.auto, c.lazy, got, c.advice)
		}
	}
}
