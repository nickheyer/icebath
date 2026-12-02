package tools

import (
	"os"
	"path/filepath"
	"testing"

	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
)

// The address of your own browser written as ${NAME} is the address the variable names to the browser tools, and is shown as it is written
func TestTheBrowserAddressIsShownAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(browserconfig.CDPURLEnv, "")
	cfg := config.New(dir)
	browserconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	b := &Browser{r: &registrant{config: cfg, sessions: newSessions(), supervisors: newSupervisors(), execs: newExecSessions()}}
	cfg.Guard(browserconfig.CDPURL, b.guard())
	t.Setenv("ICEBATH_TEST_CDP", "http://127.0.0.1:9333")
	if err := cfg.Change(browserconfig.CDPURL, "${ICEBATH_TEST_CDP}"); err != nil {
		t.Fatal(err)
	}
	if got := b.Endpoint(cfg); got != "http://127.0.0.1:9333" {
		t.Fatalf("the browser tools drive %q", got)
	}
	if got := b.Shown(cfg); got != "${ICEBATH_TEST_CDP}" {
		t.Fatalf("the address is shown as %q", got)
	}
	if got := cfg.Stored(browserconfig.CDPURL); got != "${ICEBATH_TEST_CDP}" {
		t.Fatalf("the address is kept as %v", got)
	}
	// What the logs and the messages say of the address, and of the endpoints found at its host and port, is the address as written
	said := b.r.said(cfg, "dial ws://127.0.0.1:9333/devtools/browser/x failed; asked http://127.0.0.1:9333")
	if said != "dial ws://${ICEBATH_TEST_CDP}/devtools/browser/x failed; asked ${ICEBATH_TEST_CDP}" {
		t.Fatalf("a message says %q", said)
	}
	if said := b.r.said(cfg, "dial ws://127.0.0.1:9555/devtools failed"); said != "dial ws://127.0.0.1:9555/devtools failed" {
		t.Fatalf("a message of another address says %q", said)
	}
	// Once nothing is attached live, the address is shown as the settings write it
	b.r.live.set(cfg.Profile(), "", "")
	if got := b.Shown(cfg); got != "${ICEBATH_TEST_CDP}" {
		t.Fatalf("the address is shown as %q", got)
	}
	// An address given as it is, as /browser connects to one, is shown as given
	b.Attach(t.Context(), cfg, "http://127.0.0.1:9444", "http://127.0.0.1:9444")
	if got := b.Shown(cfg); got != "http://127.0.0.1:9444" {
		t.Fatalf("the address is shown as %q", got)
	}
	if said := b.r.said(cfg, "dial ws://127.0.0.1:9444/devtools failed"); said != "dial ws://127.0.0.1:9444/devtools failed" {
		t.Fatalf("a message of an address given as it is says %q", said)
	}
}
