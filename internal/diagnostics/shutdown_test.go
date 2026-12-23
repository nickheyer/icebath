package diagnostics

import (
	"context"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	diagnosticsconfig "github.com/lotekrelay/icebath/v2/internal/diagnostics/config"
	"github.com/lotekrelay/icebath/v2/internal/running"
)

func shutdownTestDiagnostics(t *testing.T, grace string) (*Diagnostics, string) {
	t.Helper()
	prevList := runListing
	runListing = func(string, string) {}
	t.Cleanup(func() { runListing = prevList })

	dir := t.TempDir()
	cfg := config.New(dir)
	d := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(diagnosticsconfig.ShutdownGrace, grace); err != nil {
		t.Fatalf("set %s=%q: %v", diagnosticsconfig.ShutdownGrace, grace, err)
	}
	return d, dir
}

func TestAStopTheWatchdogEndsKeepsTheStatusItWasFor(t *testing.T) {
	d, dir := shutdownTestDiagnostics(t, "20ms")

	record, err := running.Join(dir, running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatalf("running.Join failed: %v", err)
	}
	t.Cleanup(func() { _ = record.Close() })
	d.Running(record)
	d.Exits(func() int { return 69 })

	exited := make(chan int, 1)
	prev := exitProcess
	exitProcess = func(code int) {
		select {
		case exited <- code:
		default:
		}
	}
	t.Cleanup(func() { exitProcess = prev })

	// Arm without disarming so the watchdog fires after its short grace period.
	_ = d.Stopping(context.Canceled, nil)

	select {
	case code := <-exited:
		if code != 69 {
			t.Fatalf("watchdog exited with %d, want 69", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown watchdog did not fire")
	}

	last, ok := running.LastServer(dir)
	if !ok {
		t.Fatal("process record was not archived as last server")
	}
	if last.ExitCode != 69 || last.ExitReason != ReasonShutdown {
		t.Fatalf("recorded exit = (%d, %q), want (69, %q)", last.ExitCode, last.ExitReason, ReasonShutdown)
	}
}

func TestAWatchdogWithNoStatusHandedEndsWithItsOwn(t *testing.T) {
	cases := []struct {
		name string
		fn   func() int
		want int
	}{
		{"nil callback", nil, shutdownExit},
		{"zero code falls back", func() int { return 0 }, shutdownExit},
		{"held status", func() int { return 69 }, 69},
		{"restart status", func() int { return 75 }, 75},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := &watchdog{exits: tc.fn}
			if got := w.status(); got != tc.want {
				t.Fatalf("status() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestTheWatchdogKeepsTheHandOverItWasArmedWith(t *testing.T) {
	d, _ := shutdownTestDiagnostics(t, "0s")
	d.Exits(func() int { return 69 })
	disarm := d.Stopping(context.Canceled, nil)
	defer disarm()

	// Replacing d.exits after Stopping must not change the armed watchdog's callback.
	d.Exits(func() int { return 75 })

	if got := d.watchdog.status(); got != 69 {
		t.Fatalf("armed watchdog status() = %d, want 69", got)
	}
	if got := d.ExitStatus(); got != 69 {
		t.Fatalf("Diagnostics.ExitStatus() = %d, want 69", got)
	}
}
