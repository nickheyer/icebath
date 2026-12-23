package slash

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	cuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/drivers"
	cuserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/server"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/server/servertest"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	computerusev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
)

// selectedElsewhere returns /computer for a profile that selected acme-desktop, a driver none of the profile's extensions brings.
func selectedElsewhere(t *testing.T) (commands, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tm := terminal.New(cfg, hooks.New(cfg))
	pm := packages.New(cfg)
	host := extensions.New(cfg, &tools.Registry{}, &skills.Registry{}, tm, pm, &sessions.Registry{})
	driver := cua.New(tm, pm, nil)
	catalog := drivers.Register(&host.Registry, driver)
	cfg.Register(config.Sections{{Key: toolsconfig.Key, Title: "Tools"}})
	cuconfig.Register(cfg, catalog.Options)
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		tm.Close()
		cfg.Close()
	})
	if err := cfg.Set(cuconfig.Backend, "acme-desktop"); err != nil {
		t.Fatal(err)
	}
	return commands{verbs: cuserver.NewVerbs(driver, catalog)}, cfg
}

// TestComputerReportsTheSelectedDriver checks that bare /computer answers about the driver the profile selected. For a profile that
// selected a driver an extension brings, the answer is about that driver, here that it is not installed, and never about the built-in
// cua-driver.
func TestComputerReportsTheSelectedDriver(t *testing.T) {
	c, cfg := selectedElsewhere(t)
	said, err := c.summary(t.Context(), cfg)
	if err != nil {
		t.Fatalf("summary() failed: %v", err)
	}
	if !strings.Contains(said, `"acme-desktop" is not installed`) || strings.Contains(said, "cua-driver") ||
		strings.Contains(said, "does not work on") {
		t.Fatalf("summary() = %q, want the selected driver acme-desktop reported as not installed and nothing about cua-driver", said)
	}
}

// TestComputerVerbsRunOnTheServer checks that each /computer verb runs what ComputerUseService runs: drivers lists the built-in driver
// and says why the selected driver is missing, status, health, permissions and grant report the missing driver instead of cua-driver,
// and a verb the command does not have is answered with its usage.
func TestComputerVerbsRunOnTheServer(t *testing.T) {
	c, cfg := selectedElsewhere(t)
	run := func(argument string) string {
		t.Helper()
		said, err := c.run(t.Context(), &slash.Call{Config: cfg, Argument: argument})
		if err != nil {
			t.Fatalf("/computer %s failed: %v", argument, err)
		}
		return said
	}
	if said := run("drivers"); !strings.Contains(said, "The selected driver is acme-desktop.") || !strings.Contains(said, "(cua), built in") ||
		!strings.Contains(said, `"acme-desktop" is not installed`) {
		t.Errorf("/computer drivers = %q, want the selected driver, the built-in cua driver and why acme-desktop is missing", said)
	}
	for _, verb := range []string{"status", "health", "permissions", "grant"} {
		if said := run(verb); !strings.Contains(said, `"acme-desktop" is not installed`) || strings.Contains(said, "cua-driver is installed") {
			t.Errorf("/computer %s = %q, want the missing acme-desktop driver reported", verb, said)
		}
	}
	if said := run("bake"); !strings.Contains(said, "/computer usage:") {
		t.Errorf("/computer bake = %q, want the usage", said)
	}
}

// TestComputerGrantNeedsTheGrantOfItsProcedure checks that /computer, as the registry gives it, holds grant to the ticket grant
// ComputerUseService.Grant needs: a connection whose ticket lacks it is refused before macOS is asked, with or without a profile named
// first, while status still runs on the same connection.
func TestComputerGrantNeedsTheGrantOfItsProcedure(t *testing.T) {
	c, cfg := selectedElsewhere(t)
	registry := slash.New()
	Register(&registry.Registry, c.verbs)
	command, _, ok := registry.Command(cfg, "/computer")
	if !ok {
		t.Fatal("/computer is not registered")
	}
	if grant := command.Rule("grant").Grant; grant != server.CanLower {
		t.Errorf("/computer grant needs %q, want %q", grant, server.CanLower)
	}
	if grant := command.Rule("status").Grant; grant != "" {
		t.Errorf("/computer status needs %q, want no grant", grant)
	}
	servertest.Ticketed(t, cfg)("default", server.PurposeNativeHTTP, server.ScopeProfile, func(ctx context.Context) {
		for _, argument := range []string{"grant", "@default grant"} {
			if said, err := command.Run(ctx, &slash.Call{Config: cfg, Argument: argument}); err == nil ||
				!strings.Contains(err.Error(), "does not carry the grant "+server.CanLower) {
				t.Errorf("/computer %s through a ticket without %s = %q, %v, want it refused", argument, server.CanLower, said, err)
			}
		}
		if said, err := command.Run(ctx, &slash.Call{Config: cfg, Argument: "status"}); err != nil ||
			!strings.Contains(said, `"acme-desktop" is not installed`) {
			t.Errorf("/computer status through the same ticket = %q, %v, want the missing acme-desktop driver reported", said, err)
		}
	})
}

// TestAnswersSayTheTypedResults checks that /computer writes its answers from the typed results: a health report says its verdict and
// each check with its mark, fix and measurements, a status says which background service does not answer and how to check it, a
// sandboxed profile's status says its sessions bring their own driver and keeps the program on the server's computer apart, and the
// permissions say which are missing.
func TestAnswersSayTheTypedResults(t *testing.T) {
	report := reported(&computerusev1.DoctorResponse{Driver: cuconfig.Cua, Verdict: computerusev1.Verdict_VERDICT_DEGRADED, Platform: "linux",
		ProgramVersion: "0.21.4", Checks: []*computerusev1.Check{
			{Name: "socket", Status: computerusev1.CheckStatus_CHECK_STATUS_PASS, Detail: "listening"},
			{Name: "tcc_accessibility", Status: computerusev1.CheckStatus_CHECK_STATUS_FAIL, Detail: "not granted", Fix: "Grant it."},
			{Name: "wayland", Status: computerusev1.CheckStatus_CHECK_STATUS_SKIP, Detail: "not on Wayland"},
			{Name: "probe", Reported: "odd", Detail: "unclear", Data: map[string]string{"display_count": "0"}},
		}})
	for _, want := range []string{"⚠ cua-driver 0.21.4 on Linux is partially working.", "✓ socket: listening",
		"✗ tcc_accessibility: not granted\n  Grant it.", "Skipped wayland: not on Wayland", "probe (odd): unclear\n  display_count: 0"} {
		if !strings.Contains(report, want) {
			t.Errorf("reported() = %q, missing %q", report, want)
		}
	}
	install := "Install it with /programs install cua-driver."
	unrun := reported(&computerusev1.DoctorResponse{Driver: cuconfig.Cua, Verdict: computerusev1.Verdict_VERDICT_UNAVAILABLE,
		Problem: "cua-driver is not installed on PATH or in standard package locations.", Fixes: []string{install}})
	if !strings.HasPrefix(unrun, "✗ cua-driver is not installed") || !strings.Contains(unrun, "\n  "+install) {
		t.Errorf("reported() for checks that could not run = %q, want the problem with the program name as written, then its fix", unrun)
	}
	contract := &computerusev1.Contract{Met: true, Version: "0.21.4", Minimum: "0.20.0"}
	daemon := &computerusev1.Daemon{Unit: "cua-driver.service", Kind: "systemd user unit", State: computerusev1.Serving_SERVING_DOWN}
	status := statused(&computerusev1.DriverStatus{Name: cuconfig.Cua, Title: "cua-driver", Builtin: true, Platform: "linux", Supported: true,
		Installed: true, Program: "/opt/cua-driver", Version: "0.21.4", Contract: contract, Running: computerusev1.Serving_SERVING_DOWN,
		Daemons: []*computerusev1.Daemon{daemon}})
	for _, want := range []string{"cua-driver 0.21.4 is installed but not ready.", "Program: /opt/cua-driver",
		"✓ It meets the runtime contract, which needs cua-driver 0.20.0 or newer.",
		"✗ Background service cua-driver.service does not answer on the default socket.", "systemctl --user status cua-driver.service"} {
		if !strings.Contains(status, want) {
			t.Errorf("statused() = %q, missing %q", status, want)
		}
	}
	sandboxed := statused(&computerusev1.DriverStatus{Name: cuconfig.Cua, Title: "cua-driver", Builtin: true, Platform: "darwin",
		Supported: true, Installed: true, Sandboxed: true, Ready: true, Program: "/opt/cua-driver", Version: "0.21.4", Contract: contract,
		Permissions: &computerusev1.DriverPermissions{Driver: cuconfig.Cua, Accessibility: stateGranted, ScreenRecording: stateDenied,
			Fixes: []string{"Ask macOS for the missing permissions with /computer grant."}}})
	for _, want := range []string{"sandboxed desktop, which brings its own copy.",
		"The program on the server's computer, which these sessions do not use:", "Program: /opt/cua-driver", "✓ Accessibility is granted.",
		"✗ Screen Recording is not granted.", "  Ask macOS for the missing permissions with /computer grant."} {
		if !strings.Contains(sandboxed, want) {
			t.Errorf("statused() for a sandboxed profile = %q, missing %q", sandboxed, want)
		}
	}
	if strings.Contains(sandboxed, "is installed and ready") {
		t.Errorf("statused() for a sandboxed profile = %q, want the program on the server's computer not called the profile's driver",
			sandboxed)
	}
	permissions := permitted(&computerusev1.DriverPermissions{Driver: cuconfig.Cua, Accessibility: stateGranted, ScreenRecording: stateDenied,
		Capture: stateDenied, App: "com.trycua.driver", Fixes: []string{"Ask macOS for the missing permissions with /computer grant."}})
	for _, want := range []string{"✓ Accessibility is granted.", "✗ Screen Recording is not granted.", "com.trycua.driver", "/computer grant"} {
		if !strings.Contains(permissions, want) {
			t.Errorf("permitted() = %q, missing %q", permissions, want)
		}
	}
	if strings.Contains(permissions, "refuses window captures") {
		t.Errorf("permitted() = %q, want the capture line left out while Screen Recording is not granted", permissions)
	}
	elsewhere := permitted(&computerusev1.DriverPermissions{Accessibility: stateNotNeeded, ScreenRecording: stateNotNeeded, Capture: stateNotNeeded})
	if !strings.Contains(elsewhere, "does not ask for") {
		t.Errorf("permitted() on a system without the permissions = %q, want it to say the system asks for neither", elsewhere)
	}
}
