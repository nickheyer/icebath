package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/memory/v1"
)

// The memory service over a folder of the test's own whose default profile has the config.yaml given
func serving(t *testing.T, written string) *service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	own := filepath.Join(dir, "profiles", "default")
	if err := os.MkdirAll(own, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(own, "config.yaml"), []byte(written), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New(dir)
	m := memory.New(cfg, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, memory: m}
}

// The Memory screen says changes ask first exactly where the memory gate holds them: memory.write_approval as a bool, or as text that
// reads on, true, yes, 1 or enabled trimmed in any case. Anything else is off
func TestStateSaysApprovalAsTheGateReadsIt(t *testing.T) {
	for _, c := range []struct {
		written string
		on      bool
	}{{"true", true}, {"'Yes'", true}, {"enabled", true}, {"' On '", true}, {"false", false}, {"maybe", false}, {"approve", false}} {
		s := serving(t, "memory:\n  write_approval: "+c.written+"\n")
		state, err := s.State(context.Background(), &memoryv1.StateRequest{Profile: "default"})
		if err != nil {
			t.Fatalf("write_approval %s: %v", c.written, err)
		}
		if state.GetApproval() != c.on {
			t.Errorf("write_approval %s reads as %t on the Memory screen, want %t", c.written, state.GetApproval(), c.on)
		}
	}
}

// A change of the notes the scan of memory flags is refused saying in a sentence what its text holds: an invisible character by its code
// point, any other finding by the pattern it matches
func TestAFlaggedChangeIsRefusedSayingWhatItsTextHolds(t *testing.T) {
	invisible := said(memory.Result{Problem: memory.Flagged, Detail: "invisible_unicode_U+200B"})
	if !strings.HasPrefix(invisible, "The text holds the invisible character U+200B, which can hide instructions. ") ||
		!strings.HasSuffix(invisible, "so it was not saved.") {
		t.Errorf("a change holding an invisible character is refused as %q", invisible)
	}
	pattern := said(memory.Result{Problem: memory.Flagged, Detail: "read_secrets"})
	if !strings.HasPrefix(pattern, "The text matches read_secrets, a pattern of text that could steer the agent. ") {
		t.Errorf("a change matching a pattern is refused as %q", pattern)
	}
	if held := waits(memory.Result{Problem: memory.Flagged, Detail: "read_secrets"}); !strings.HasSuffix(held, " The change still waits.") {
		t.Errorf("a held change the scan flags is told as %q", held)
	}
}
