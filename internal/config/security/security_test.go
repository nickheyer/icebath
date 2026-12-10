package security

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
)

// serviceSettings creates an isolated test Config with an HTTP/HTTPS address setting and a secret key setting.
func serviceSettings(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "svc", Title: "Service", Settings: []config.Setting{
		{Key: "svc.address", Title: "Address", Default: "", Empty: true, Starts: []string{"http://", "https://"}},
		{Key: "svc.key", Title: "Key", Default: "", Empty: true, Secret: true},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// Cleartext address findings display variable references verbatim and strip userinfo and queries; sections with a secret key report High severity.
func TestAddressesShowNoKey(t *testing.T) {
	const key = "pear2290"
	t.Setenv("ICEBATH_TEST_SVC", "http://svc.example.test:8080/"+key)
	t.Setenv("ICEBATH_TEST_SVC_KEY", key)
	for _, c := range []struct {
		written, want string
		keyed         bool
	}{
		{"${ICEBATH_TEST_SVC}", "Service is reached unencrypted at ${ICEBATH_TEST_SVC}", false},
		{"http://svc.example.test:8080/${ICEBATH_TEST_SVC_KEY}/v1", "Service is reached unencrypted at http://svc.example.test:8080/", true},
		{"http://user:" + key + "@svc.example.test:8080/v1?key=" + key, "Service is reached unencrypted at http://svc.example.test:8080/v1", false},
	} {
		cfg := serviceSettings(t)
		if err := cfg.Set("svc.address", c.written); err != nil {
			t.Fatal(err)
		}
		severity := security.Medium
		if c.keyed {
			severity = security.High
			if err := cfg.Set("svc.key", "${ICEBATH_TEST_SVC_KEY}"); err != nil {
				t.Fatal(err)
			}
		}
		found, err := addresses(t.Context(), cfg)
		if err != nil || len(found) != 1 || found[0].Key != "svc.address" || found[0].Severity != severity {
			t.Fatalf("%s: check returned %+v, %v", c.written, found, err)
		}
		title := found[0].Title
		if !strings.HasPrefix(title, c.want) || strings.Contains(title, key) {
			t.Errorf("%s: finding title = %q, want prefix %q without key", c.written, title, c.want)
		}
	}
}

// Loopback HTTP addresses (direct or via variable reference) and HTTPS URLs produce no findings.
func TestAddressesKeepQuietOffTheNetwork(t *testing.T) {
	t.Setenv("ICEBATH_TEST_SVC", "http://127.0.0.1:8080/pear2290")
	for _, written := range []string{"${ICEBATH_TEST_SVC}", "http://localhost:8080/v1", "https://svc.example.test/v1"} {
		cfg := serviceSettings(t)
		if err := cfg.Set("svc.address", written); err != nil {
			t.Fatal(err)
		}
		if found, err := addresses(t.Context(), cfg); err != nil || len(found) != 0 {
			t.Errorf("%q: check returned %+v, %v", written, found, err)
		}
	}
}
