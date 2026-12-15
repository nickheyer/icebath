package diskcleanup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	diskcleanupconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/config"
)

func TestProfileHostHoldsAndStop(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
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
	if err := cfg.Set(diskcleanupconfig.Checkpoints, false); err != nil {
		t.Fatal(err)
	}
	tidy := cleanup.New(cfg, nil)
	t.Cleanup(func() {
		_ = tidy.Close()
		cfg.Close()
	})
	host := profileHost{cleanup: tidy}

	if got := host.Holds("default"); got != "" {
		t.Fatalf("Holds(idle) = %q, want empty", got)
	}

	// Trigger a mend record so we can confirm Stop evicts profile state after halting.
	if err := os.MkdirAll(cleanup.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cleanup.Path(cfg), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tidy.Load(cfg); err != nil {
		t.Fatal(err)
	}
	if _, mended := tidy.Mended("default"); !mended {
		t.Fatal("expected mend record before Stop")
	}

	// Freeze writes so Run enters Busy and pauses right before saving its record.
	unfreeze := tidy.Freeze()
	runDone := make(chan error, 1)
	go func() {
		_, err := tidy.Run(t.Context(), cfg, cleanup.ByPerson)
		runDone <- err
	}()

	deadline := time.Now().Add(5 * time.Second)
	for !tidy.Busy("default") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !tidy.Busy("default") {
		unfreeze()
		t.Fatal("sweep did not enter Busy state")
	}

	wantMsg := "Disk cleanup is deleting files for this profile. Wait for it to finish."
	if got := host.Holds("default"); got != wantMsg {
		unfreeze()
		t.Fatalf("Holds(active) = %q, want %q", got, wantMsg)
	}

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- host.Stop("default")
	}()
	// Release Freeze after a brief yield so Halt cancels the sweep while blocked in change, then lets it finish and Evict.
	time.Sleep(15 * time.Millisecond)
	unfreeze()

	if err := <-stopDone; err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
	if err := <-runDone; err != nil && !errors.Is(err, cleanup.ErrStopped) {
		t.Fatalf("Run() error = %v, want nil or ErrStopped", err)
	}
	if got := host.Holds("default"); got != "" {
		t.Fatalf("Holds(after Stop) = %q, want empty", got)
	}
	if _, mended := tidy.Mended("default"); mended {
		t.Fatal("Stop did not evict profile state after Halt")
	}
}
