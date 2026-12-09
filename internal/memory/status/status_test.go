package status

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	"github.com/nickheyer/icebath/v2/internal/status"
)

// Whether a row of the label is among the rows, or among the rows under them
func holds(rows []status.Row, label string) bool {
	for _, row := range rows {
		if row.Label == label || holds(row.Rows, label) {
			return true
		}
	}
	return false
}

// The full report shows the changes waiting for approval, none waiting as it is here, exactly where the memory gate holds writes:
// memory.write_approval as a bool, or as text that reads on, true, yes, 1 or enabled trimmed in any case
func TestPendingApprovalsShowWhereTheGateHoldsWrites(t *testing.T) {
	for _, c := range []struct {
		written string
		shown   bool
	}{{"true", true}, {"'Yes'", true}, {"enabled", true}, {"' On '", true}, {"false", false}, {"maybe", false}, {"approve", false}} {
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
		t.Setenv(config.ManagedSystemEnv, "")
		own := filepath.Join(dir, "profiles", "default")
		if err := os.MkdirAll(own, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(own, "config.yaml"), []byte("memory:\n  write_approval: "+c.written+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := config.New(dir)
		m := memory.New(cfg, nil, nil)
		if err := cfg.Load(); err != nil {
			t.Fatal(err)
		}
		var rows []status.Row
		for _, section := range (report{memory: m}).Sections(context.Background(), status.Ask{Config: cfg.In("default"), Depth: status.Full}) {
			rows = append(rows, section.Rows...)
		}
		if got := holds(rows, "Pending approvals"); got != c.shown {
			t.Errorf("write_approval %s shows the changes waiting for approval %t, want %t: %+v", c.written, got, c.shown, rows)
		}
	}
}
