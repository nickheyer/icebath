package monitoring

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

func TestTestLeavesExportQueueUnchanged(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	mo := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	mo.opening()
	mo.taken(true, true, 100)
	mo.Tell(Event{Name: Tested})
	before, _ := mo.Queued()
	if before != 1 {
		t.Fatalf("Queued() after Tell = %d, want 1", before)
	}
	mo.Test(context.Background())
	after, _ := mo.Queued()
	if after != before {
		t.Fatalf("Queued() after Test = %d, want %d", after, before)
	}
}
