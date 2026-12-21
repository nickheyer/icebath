package skills

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Verify a skill history entry written after a process died partway through writing the entry before it can still be found: the cut
// line is closed off, so the new entry is read on its own instead of joining the cut line, which would lose it from the history and
// leave its change impossible to roll back.
func TestAnEntryAfterACutLineIsInTheHistory(t *testing.T) {
	s := testScope(t)
	if err := os.MkdirAll(filepath.Dir(s.LogPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.LogPath(), []byte(`{"id":"aaaaaa","action":"edit","sk`), 0o644); err != nil {
		t.Fatal(err)
	}
	id, err := s.write(context.Background(), "edit", "skill-a", nil, nil, ActorUser, nil)
	if err != nil {
		t.Fatal(err)
	}
	if entry, found, err := s.Entry(id); err != nil || !found || entry.Skill != "skill-a" {
		t.Errorf("the entry written after a cut line reads as found %v (%v) for skill %q, want it found for skill-a", found, err, entry.Skill)
	}
}
