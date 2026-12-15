package config_test

import "testing"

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
