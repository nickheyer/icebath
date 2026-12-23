package config

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

// TestTheSuspendAddressIsShownAsASecret verifies that the suspend address, which carries whatever tells the host a suspend request comes
// from this machine since the request carries nothing else, is a secret as the status report's address is: wherever the settings show
// it (/settings in a chat included) it is masked, its key and path with it, and a reference to the variable that holds it is shown.
func TestTheSuspendAddressIsShownAsASecret(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	registerLifecycle(cfg)
	_, setting, ok := cfg.Setting(SuspendURL)
	if !ok {
		t.Fatalf("%s is not registered", SuspendURL)
	}
	const address = "https://host.example/v1/machines/m-1/suspend/k3y-secret"
	if said := security.Said(setting, address); !setting.Secret || said != config.Hidden || strings.Contains(said, "k3y") {
		t.Errorf("%s is secret %v and said as %q, want a secret said as %q", SuspendURL, setting.Secret, said, config.Hidden)
	}
	if said := security.Said(setting, "${ICEBATH_SLEEP_URL}"); said != "${ICEBATH_SLEEP_URL}" {
		t.Errorf("a reference is said as %q, want it as written", said)
	}
}
