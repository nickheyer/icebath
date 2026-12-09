package security

import (
	"path/filepath"
	"strings"
	"testing"

	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
)

// browserSettings returns the settings of a profile of the test's own with the browser section. The administrator's folder is one of the
// test's own, and the variable that sets the browser address is blank, because a variable that is not blank decides the address
func browserSettings(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(browserconfig.CDPURLEnv, "")
	cfg := config.New(dir)
	browserconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// The finding for a browser reached over plain HTTP names the address as the settings write it: a ${NAME} reference in place of the key
// its variable holds, whole or in the path, and an address written out without its user info, its query and its long path segments
func TestAttachShowsNoKey(t *testing.T) {
	const key = "plum4417"
	long := strings.Repeat("k", 40)
	t.Setenv("ICEBATH_TEST_CDP", "http://browser.example.test:9222/"+key)
	t.Setenv("ICEBATH_TEST_CDP_KEY", key)
	for _, c := range []struct {
		written, want string
	}{
		{"${ICEBATH_TEST_CDP}", "The browser address is ${ICEBATH_TEST_CDP}. "},
		{"http://browser.example.test:9222/devtools/browser/${ICEBATH_TEST_CDP_KEY}",
			"The browser address is http://browser.example.test:9222/devtools/browser/"},
		{"http://user:" + key + "@browser.example.test:9222/" + long + "/json?token=" + key,
			"The browser address is http://browser.example.test:9222/***/json. "},
	} {
		cfg := browserSettings(t)
		if err := cfg.Set(browserconfig.CDPURL, c.written); err != nil {
			t.Fatal(err)
		}
		found, err := attach(t.Context(), cfg)
		if err != nil || len(found) != 1 || found[0].Severity != security.High {
			t.Fatalf("%s: the check found %+v, %v", c.written, found, err)
		}
		about := found[0].About
		if !strings.HasPrefix(about, c.want) || strings.Contains(about, key) || strings.Contains(about, long) {
			t.Errorf("%s: the finding reads %q, want it to start %q without the key", c.written, about, c.want)
		}
	}
}

// A browser on this computer, written as a reference or as an address, gives no finding
func TestAttachKeepsQuietOnLoopback(t *testing.T) {
	t.Setenv("ICEBATH_TEST_CDP", "http://127.0.0.1:9222/plum4417")
	for _, written := range []string{"${ICEBATH_TEST_CDP}", "ws://localhost:9222/devtools/browser/plum4417"} {
		cfg := browserSettings(t)
		if err := cfg.Set(browserconfig.CDPURL, written); err != nil {
			t.Fatal(err)
		}
		if found, err := attach(t.Context(), cfg); err != nil || len(found) != 0 {
			t.Errorf("%q: the check found %+v, %v", written, found, err)
		}
	}
}
