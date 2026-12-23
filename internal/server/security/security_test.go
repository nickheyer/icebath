package security

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// settingsOf loads a new settings folder for the test on its default profile, with the server's variables gone from the environment.
func settingsOf(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, name := range []string{serverconfig.AddressVariable, serverconfig.TokenVariable} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	serverconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// found runs check on cfg and returns its findings, failing the test when the check could not look.
func found(t *testing.T, check func(context.Context, *config.Config) ([]security.Finding, error), cfg *config.Config) []security.Finding {
	t.Helper()
	findings, err := check(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return findings
}

// TestAWeakPasswordSaysWhereItIsChanged verifies every branch of the password check: no finding before a password exists or for a
// strong one, a weak password ICEBATH_SERVER_TOKEN gives named with its variable and without a repair, a weak saved password offered
// with its setting and a repair that saves a strong one in the keys file, and a high severity while the server listens beyond this
// computer.
func TestAWeakPasswordSaysWhereItIsChanged(t *testing.T) {
	cfg := settingsOf(t)
	if findings := found(t, password, cfg); len(findings) != 0 {
		t.Errorf("findings with no password = %+v, want 0 since the server generates a strong password", findings)
	}
	t.Setenv(serverconfig.TokenVariable, "a-strong-password-0123456789")
	if findings := found(t, password, cfg); len(findings) != 0 {
		t.Errorf("findings with a strong password = %+v, want 0", findings)
	}

	t.Setenv(serverconfig.TokenVariable, "weak")
	findings := found(t, password, cfg)
	if len(findings) != 1 {
		t.Fatalf("findings with a weak %s = %+v, want 1", serverconfig.TokenVariable, findings)
	}
	given := findings[0]
	if given.Severity != security.Medium || given.Repair != nil || given.Repairs != "" || given.Setting != "" ||
		!strings.Contains(given.Fix, serverconfig.TokenVariable) || !strings.Contains(given.About, serverconfig.TokenVariable) {
		t.Errorf("finding for a weak %s = %+v, want the variable named, without a repair or a setting", serverconfig.TokenVariable,
			given)
	}
	t.Setenv(serverconfig.AddressVariable, "0.0.0.0:7433")
	if findings := found(t, password, cfg); len(findings) != 1 || findings[0].Severity != security.High {
		t.Errorf("findings with a weak password while the server listens beyond this computer = %+v, want 1 of high severity",
			findings)
	}
	os.Unsetenv(serverconfig.AddressVariable)
	os.Unsetenv(serverconfig.TokenVariable)

	if err := server.SavePassword(cfg, "weak-password"); err != nil {
		t.Fatal(err)
	}
	findings = found(t, password, cfg)
	if len(findings) != 1 {
		t.Fatalf("findings with a weak saved password = %+v, want 1", findings)
	}
	kept := findings[0]
	if kept.Repair == nil || kept.Setting != serverconfig.Token || !strings.Contains(kept.Fix, "/security fix server.password") {
		t.Fatalf("finding for a weak saved password = %+v, want its setting and a repair", kept)
	}
	if _, err := kept.Repair(t.Context()); err != nil {
		t.Fatalf("the repair failed: %v", err)
	}
	if token := cfg.GetString(serverconfig.Token); len(token) != 64 || server.Weak(token) {
		t.Errorf("the repair saved %q, want a random 64-character password", token)
	}
	if written := fmt.Sprint(cfg.Written(serverconfig.Token)); !config.Reference(written) {
		t.Errorf("the repair wrote server.token = %q to the settings file, want a reference to the keys file", written)
	}
	if findings := found(t, password, cfg); len(findings) != 0 {
		t.Errorf("findings after the repair = %+v, want 0", findings)
	}
}

// TestARemoteAddressSaysWhereItIsChanged verifies the address check: no finding on a loopback address, an address
// ICEBATH_SERVER_ADDRESS gives named with its variable and without a repair, a saved address repaired to this computer's loopback
// address, and in a container a fix that publishes the port on your computer's loopback address.
func TestARemoteAddressSaysWhereItIsChanged(t *testing.T) {
	cfg := settingsOf(t)
	if findings := found(t, address, cfg); len(findings) != 0 {
		t.Errorf("findings on the default loopback address = %+v, want 0", findings)
	}
	contained := proc.Contained()
	t.Setenv(serverconfig.AddressVariable, "0.0.0.0:7433")
	findings := found(t, address, cfg)
	if len(findings) != 1 || findings[0].Repair != nil || findings[0].Setting != "" {
		t.Fatalf("findings with %s=0.0.0.0:7433 = %+v, want 1 without a repair or a setting", serverconfig.AddressVariable,
			findings)
	}
	want := serverconfig.AddressVariable
	if contained {
		want = "docker run -p 127.0.0.1:7433:7433"
	}
	if !strings.Contains(findings[0].Fix, want) {
		t.Errorf("fix with %s set = %q, want it to say %s", serverconfig.AddressVariable, findings[0].Fix, want)
	}
	os.Unsetenv(serverconfig.AddressVariable)

	if err := cfg.Set(serverconfig.Address, "0.0.0.0:7433"); err != nil {
		t.Fatal(err)
	}
	findings = found(t, address, cfg)
	if len(findings) != 1 {
		t.Fatalf("findings with server.address 0.0.0.0:7433 = %+v, want 1", findings)
	}
	if contained {
		if findings[0].Repair != nil {
			t.Errorf("finding in a container = %+v, want it without a repair", findings[0])
		}
		return
	}
	if findings[0].Repair == nil || findings[0].Setting != serverconfig.Address {
		t.Fatalf("finding for a saved address = %+v, want its setting and a repair", findings[0])
	}
	if _, err := findings[0].Repair(t.Context()); err != nil {
		t.Fatalf("the repair failed: %v", err)
	}
	if got := cfg.GetString(serverconfig.Address); got != "127.0.0.1:7433" {
		t.Errorf("server.address after the repair = %q, want 127.0.0.1:7433", got)
	}
	if findings := found(t, address, cfg); len(findings) != 0 {
		t.Errorf("findings after the repair = %+v, want 0", findings)
	}
}
