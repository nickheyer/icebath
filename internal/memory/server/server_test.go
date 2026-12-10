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

// serving creates an isolated test Memory RPC service with the given default profile config.yaml.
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

// TestStateSaysApprovalAsTheGateReadsIt verifies State.Approval matches memory.Approval for boolean and string config values.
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
			t.Errorf("write_approval %s: State.Approval = %t, want %t", c.written, state.GetApproval(), c.on)
		}
	}
}

// TestAFlaggedChangeIsRefusedSayingWhatItsTextHolds verifies refusal messages for invisible-character and prompt-injection findings.
func TestAFlaggedChangeIsRefusedSayingWhatItsTextHolds(t *testing.T) {
	invisible := said(memory.Result{Problem: memory.Flagged, Detail: "invisible_unicode_U+200B"})
	if !strings.HasPrefix(invisible, "The text contains invisible character U+200B, which can hide instructions. ") ||
		!strings.HasSuffix(invisible, "so this entry was not saved.") {
		t.Errorf("invisible-character refusal = %q", invisible)
	}
	pattern := said(memory.Result{Problem: memory.Flagged, Detail: "read_secrets"})
	if !strings.HasPrefix(pattern, "The text matches read_secrets, a pattern that could steer the agent. ") {
		t.Errorf("pattern refusal = %q", pattern)
	}
	if held := waits(memory.Result{Problem: memory.Flagged, Detail: "read_secrets"}); !strings.HasSuffix(held, " The change remains pending.") {
		t.Errorf("pending flagged refusal = %q", held)
	}
}
