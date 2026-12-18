package kernel

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	diagnosticsconfig "github.com/nickheyer/icebath/v2/internal/diagnostics/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/update"
)

func TestServingProgramWiresExitStatusToDiagnostics(t *testing.T) {
	root := t.TempDir()
	for name, folder := range map[string]string{
		"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state",
		"AppData": "home/appdata", "LocalAppData": "home/localappdata",
		profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed",
	} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")

	ctx, end := context.WithCancel(t.Context())
	defer end()
	dir := filepath.Join(root, "icebath")
	cfg := config.New(dir)
	p := ComposeHeadless(ctx, end, cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(diagnosticsconfig.ShutdownGrace, "0s"); err != nil {
		t.Fatal(err)
	}

	// Start with Serving=true and an unknown profile so Start wires diagnostics.Exits and exits cleanly without binding a server.
	_ = p.Start(RunOptions{
		Serving:  true,
		Dir:      dir,
		Picked:   "missing-test-profile",
		PickedBy: "--profile",
	}, nil)

	if got := p.di.ExitStatus(); got != 1 {
		t.Fatalf("ExitStatus with zero exitCode = %d, want 1", got)
	}
	p.exitCode.Store(install.HeldExit)
	if got := p.di.ExitStatus(); got != install.HeldExit {
		t.Fatalf("ExitStatus with HeldExit = %d, want %d", got, install.HeldExit)
	}
	p.exitCode.Store(launch.RestartExit)
	if got := p.di.ExitStatus(); got != launch.RestartExit {
		t.Fatalf("ExitStatus with RestartExit = %d, want %d", got, launch.RestartExit)
	}
}

func TestSettleStopSkipsUpdateRestartMarkWhenStopOrdered(t *testing.T) {
	root := t.TempDir()
	for name, folder := range map[string]string{
		"HOME": "home", "USERPROFILE": "home", "XDG_CONFIG_HOME": "home/config",
		"XDG_CACHE_HOME": "home/cache", "XDG_DATA_HOME": "home/data", "XDG_STATE_HOME": "home/state",
		"AppData": "home/appdata", "LocalAppData": "home/localappdata",
		profile.HomeEnv: "icebath", config.ManagedDirEnv: "managed",
	} {
		t.Setenv(name, filepath.Join(root, filepath.FromSlash(folder)))
	}
	t.Setenv(config.ManagedSystemEnv, "")

	ctx, end := context.WithCancel(t.Context())
	defer end()
	dir := filepath.Join(root, "icebath")
	cfg := config.New(dir)
	p := ComposeHeadless(ctx, end, cfg)
	t.Cleanup(func() { _ = p.Stop() })

	serverHere, err := install.Present(install.Announce{
		Key:        "test-server",
		Purpose:    install.Server,
		Settings:   dir,
		Profile:    profile.Default,
		Supervisor: install.Supervisor{Kind: install.Systemd, Name: "icebath.service", Scope: "user"},
	}, nil, nil)
	if err != nil {
		t.Fatalf("Present(server): %v", err)
	}
	defer serverHere.Close()
	p.daemon.Present(serverHere)

	updaterHere, err := install.Present(install.Announce{
		Key:      "test-updater",
		Purpose:  install.Window,
		Settings: dir,
		Profile:  profile.Default,
	}, nil, nil)
	if err != nil {
		t.Fatalf("Present(updater): %v", err)
	}
	defer updaterHere.Close()

	asked, err := updaterHere.Asking(install.Ask{Reason: install.Updating, Settings: dir, Want: install.Spare})
	if err != nil {
		t.Fatalf("Asking: %v", err)
	}
	defer asked.Close()
	if err := asked.Go("updated"); err != nil {
		t.Fatalf("Go: %v", err)
	}

	if got := p.settleStop(update.StopOrdered, serverHere); got != update.StopOrdered {
		t.Fatalf("settleStop(StopOrdered) = %v, want StopOrdered", got)
	}
	if p.rn.Restarts() {
		t.Fatal("runner was marked restarting even though service manager reported StopOrdered")
	}

	if got := p.settleStop(update.StopUnknown, serverHere); got != update.StopUnknown {
		t.Fatalf("settleStop(StopUnknown) = %v, want StopUnknown", got)
	}
	if !p.rn.Restarts() {
		t.Fatal("runner was not marked restarting on StopUnknown with live update ask")
	}
}
