package tree

import (
	"testing"
	"time"
)

// TestSnapshotEndsWithAProjectChange verifies that a cached snapshot serves pages only while the projects stand as they did when it was
// built, and never when they could not be read.
func TestSnapshotEndsWithAProjectChange(t *testing.T) {
	snap := &snapshot{made: time.Now(), stale: map[string]bool{}, catalog: "digest-a"}
	if !snap.serves("project-a", "digest-a") {
		t.Error("serves() refused a snapshot of unchanged projects")
	}
	if snap.serves("project-a", "digest-b") {
		t.Error("serves() kept serving after a project changed")
	}
	if unread := (&snapshot{made: time.Now(), stale: map[string]bool{}}); unread.serves("project-a", "") {
		t.Error("serves() served a snapshot whose projects could not be read")
	}
}

// TestForgetDropsEverySnapshot verifies that Forget drops and closes the snapshots of every profile.
func TestForgetDropsEverySnapshot(t *testing.T) {
	trees := New()
	stopped := 0
	for _, profile := range []string{"profile-a", "profile-b"} {
		trees.keep(profile, &snapshot{stale: map[string]bool{}, stop: func() { stopped++ }}, true)
	}
	trees.Forget()
	if len(trees.snapshots) != 0 || len(trees.order) != 0 || stopped != 2 {
		t.Errorf("Forget() left %d snapshots and %d profiles, stopped %d feeds", len(trees.snapshots), len(trees.order), stopped)
	}
}
