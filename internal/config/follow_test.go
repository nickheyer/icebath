package config_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestChangesTracksWritesAndFreshened(t *testing.T) {
	cfg, _ := setup(t)
	t.Cleanup(func() { cfg.Close() })

	before := cfg.Changes()
	_ = cfg.GetString("agent.model")
	if got := cfg.Changes(); got != before {
		t.Fatalf("Changes() changed on Get: %d -> %d", before, got)
	}

	if err := cfg.Set("agent.model", "alpha"); err != nil {
		t.Fatal(err)
	}
	afterSet := cfg.Changes()
	if afterSet <= before {
		t.Fatalf("Changes() did not grow after Set: before=%d after=%d", before, afterSet)
	}

	// Setting the already written value does not change file bytes or bump Changes().
	if err := cfg.Set("agent.model", "alpha"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Changes(); got != afterSet {
		t.Fatalf("Changes() grew after no-op Set: %d -> %d", afterSet, got)
	}

	cfg.Freshened("default")
	if got := cfg.Changes(); got <= afterSet {
		t.Fatalf("Changes() did not grow after Freshened: before=%d after=%d", afterSet, got)
	}
}

func TestFollowProfilesDetectsCreatedAndRemovedProfile(t *testing.T) {
	cfg, dir := setup(t)
	t.Cleanup(func() { cfg.Close() })

	profilesDir := filepath.Join(dir, "profiles")
	if err := os.MkdirAll(profilesDir, 0o700); err != nil {
		t.Fatal(err)
	}

	fired := make(chan struct{}, 4)
	stop := cfg.FollowProfiles(func() {
		select {
		case fired <- struct{}{}:
		default:
		}
	})
	t.Cleanup(stop)

	wait := func(step string) {
		t.Helper()
		select {
		case <-fired:
		case <-time.After(5 * time.Second):
			t.Fatalf("FollowProfiles did not fire after %s", step)
		}
	}

	// Moving the staged profile into profiles/ atomically ensures creation fires once.
	staged := filepath.Join(dir, "stage-x")
	if err := os.MkdirAll(staged, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staged, "config.yaml"), []byte("agent:\n  model: first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(profilesDir, "x")
	if err := os.Rename(staged, target); err != nil {
		t.Fatal(err)
	}
	wait("creating profiles/x/config.yaml")

	if err := os.Remove(filepath.Join(target, "config.yaml")); err != nil {
		t.Fatal(err)
	}
	wait("removing profiles/x/config.yaml")

	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	wait("removing profiles/x")
}
