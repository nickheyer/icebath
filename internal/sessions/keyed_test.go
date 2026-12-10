package sessions

import (
	"slices"
	"testing"
)

// naming is a test Keying registrant.
type naming []string

func (naming) Stores() map[string]Store { return nil }

func (n naming) KeyedConfig() []string { return n }

// TestKeyedConfigGathersEveryRegistrant verifies KeyedConfig aggregates, deduplicates, and sorts keys across host and nested registries.
func TestKeyedConfigGathersEveryRegistrant(t *testing.T) {
	host := &Sessions{}
	if keys := host.KeyedConfig(); len(keys) != 0 {
		t.Fatalf("empty registry KeyedConfig = %v, want empty", keys)
	}
	nested := &Registry{}
	host.Register(nested)
	host.Register(naming{"inbox", "onboarding"})
	nested.Register(naming{"inbox", "drafts"})
	nested.Register(lines{dir: t.TempDir()})
	want := []string{"drafts", "inbox", "onboarding"}
	if keys := host.KeyedConfig(); !slices.Equal(keys, want) {
		t.Errorf("host.KeyedConfig() = %v, want %v", keys, want)
	}
	if keys := nested.KeyedConfig(); !slices.Equal(keys, want) {
		t.Errorf("nested.KeyedConfig() = %v, want %v", keys, want)
	}
	// Standalone unhosted registry collects only its own registrants.
	alone := &Registry{}
	alone.Register(naming{"zeta", "alpha", "zeta"})
	if keys := alone.KeyedConfig(); !slices.Equal(keys, []string{"alpha", "zeta"}) {
		t.Errorf("alone.KeyedConfig() = %v, want [alpha zeta]", keys)
	}
}
