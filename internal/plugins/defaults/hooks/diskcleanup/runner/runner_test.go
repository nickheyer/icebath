package runner

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
)

func TestSweepDoesNotWarnOnExpectedStopErrors(t *testing.T) {
	setup := func(t *testing.T) (*config.Config, *cleanup.Cleanup, service, *bytes.Buffer) {
		t.Helper()
		dir := t.TempDir()
		managed := filepath.Join(dir, "managed")
		if err := os.MkdirAll(managed, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(managed, "config.yaml"), []byte("disk_cleanup:\n  enabled: true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(config.ManagedDirEnv, managed)
		t.Setenv(config.ManagedSystemEnv, "")
		cfg := config.New(filepath.Join(dir, "icebath"))
		diskcleanupconfig.Register(cfg)
		if err := cfg.Load(); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Use("default"); err != nil {
			t.Fatal(err)
		}
		tidy := cleanup.New(cfg, nil)
		var buf bytes.Buffer
		prev := log.Logger
		log.Logger = zerolog.New(&buf)
		t.Cleanup(func() {
			log.Logger = prev
			_ = tidy.Close()
			cfg.Close()
		})
		return cfg, tidy, service{config: cfg, cleanup: tidy}, &buf
	}

	t.Run("ErrMoving is not logged as a warning", func(t *testing.T) {
		_, tidy, svc, buf := setup(t)
		tidy.Moving(func(profile string) bool { return profile == "default" })
		svc.sweep(t.Context(), "default")
		if buf.Len() > 0 {
			t.Fatalf("unexpected warning logged for ErrMoving: %s", buf.String())
		}
	})

	t.Run("ErrStopped is not logged as a warning", func(t *testing.T) {
		_, _, svc, buf := setup(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		svc.sweep(ctx, "default")
		if buf.Len() > 0 {
			t.Fatalf("unexpected warning logged for ErrStopped: %s", buf.String())
		}
	})

	t.Run("ErrClosed is not logged as a warning", func(t *testing.T) {
		_, tidy, svc, buf := setup(t)
		if err := tidy.Close(); err != nil {
			t.Fatal(err)
		}
		svc.sweep(t.Context(), "default")
		if buf.Len() > 0 {
			t.Fatalf("unexpected warning logged for ErrClosed: %s", buf.String())
		}
	})

	t.Run("ErrGone is not logged as a warning", func(t *testing.T) {
		_, _, svc, buf := setup(t)
		svc.sweep(t.Context(), "removed")
		if buf.Len() > 0 {
			t.Fatalf("unexpected warning logged for ErrGone: %s", buf.String())
		}
	})

	t.Run("unexpected error logs warning", func(t *testing.T) {
		cfg, _, svc, buf := setup(t)
		// Replacing the lock file path with a directory causes fsx.Lock to fail with an unexpected error.
		lockDir := filepath.Join(cleanup.Dir(cfg), "tracked.json.lock")
		if err := os.MkdirAll(lockDir, 0o700); err != nil {
			t.Fatal(err)
		}
		svc.sweep(t.Context(), "default")
		if !strings.Contains(buf.String(), "Scheduled disk cleanup failed") {
			t.Fatalf("expected warning for lock error, got %q", buf.String())
		}
	})
}
