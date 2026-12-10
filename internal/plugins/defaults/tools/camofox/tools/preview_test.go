package tools

import (
	"slices"
	"testing"
)

// TestSnapshotDeclaresItsPreview verifies that browser_snapshot configures a long preview envelope.
func TestSnapshotDeclaresItsPreview(t *testing.T) {
	found := false
	for _, def := range (&registrant{}).Tools() {
		p := def.Preview
		if def.Name != Snapshot {
			if p.Whole || p.Long || len(p.Bodies) > 0 || len(p.Scalars) > 0 {
				t.Errorf("%s Preview = %+v, want zero value", def.Name, p)
			}
			continue
		}
		found = true
		if p.Whole || !p.Long || !slices.Equal(p.Bodies, []string{"snapshot"}) ||
			!slices.Equal(p.Scalars, []string{"url", "title", "truncated", "count", "total_count"}) {
			t.Errorf("%s Preview = %+v, want Long=true with snapshot body and metadata scalars", Snapshot, p)
		}
	}
	if !found {
		t.Errorf("missing tool %s", Snapshot)
	}
}
