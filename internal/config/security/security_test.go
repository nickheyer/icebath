package security

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
)

// serviceSettings returns the settings of a profile of the test's own with one service section: an address that takes http and https, and
// a secret key. The administrator's folder is one of the test's own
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

// The finding for a service reached over plain HTTP names the address as the settings write it: a ${NAME} reference in place of what its
// variable holds, whole or in the path, and an address written out without its user info and its query. A section with a key gives the
// higher severity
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
			t.Fatalf("%s: the check found %+v, %v", c.written, found, err)
		}
		title := found[0].Title
		if !strings.HasPrefix(title, c.want) || strings.Contains(title, key) {
			t.Errorf("%s: the finding is titled %q, want it to start %q without the key", c.written, title, c.want)
		}
	}
}

// An address on this computer, written as a reference or as an address, and an address over https give no finding
func TestAddressesKeepQuietOffTheNetwork(t *testing.T) {
	t.Setenv("ICEBATH_TEST_SVC", "http://127.0.0.1:8080/pear2290")
	for _, written := range []string{"${ICEBATH_TEST_SVC}", "http://localhost:8080/v1", "https://svc.example.test/v1"} {
		cfg := serviceSettings(t)
		if err := cfg.Set("svc.address", written); err != nil {
			t.Fatal(err)
		}
		if found, err := addresses(t.Context(), cfg); err != nil || len(found) != 0 {
			t.Errorf("%q: the check found %+v, %v", written, found, err)
		}
	}
}
