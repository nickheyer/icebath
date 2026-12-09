package sessions

import (
	"slices"
	"testing"
)

// naming is a registrant that keeps no store and names model settings keys for the store to keep an index of
type naming []string

func (naming) Stores() map[string]Store { return nil }

func (n naming) KeyedConfig() []string { return n }

// The keys come from every registrant that names some, in the host registry and in a nested one, sorted and each once, and a nested
// registry answers with the host's keys, so every store reads the same keys whichever registry it was given
func TestKeyedConfigGathersEveryRegistrant(t *testing.T) {
	host := &Sessions{}
	if keys := host.KeyedConfig(); len(keys) != 0 {
		t.Fatalf("a registry without registrants names %v", keys)
	}
	nested := &Registry{}
	host.Register(nested)
	host.Register(naming{"inbox", "onboarding"})
	nested.Register(naming{"inbox", "drafts"})
	nested.Register(lines{dir: t.TempDir()})
	want := []string{"drafts", "inbox", "onboarding"}
	if keys := host.KeyedConfig(); !slices.Equal(keys, want) {
		t.Errorf("the host names %v, want %v", keys, want)
	}
	if keys := nested.KeyedConfig(); !slices.Equal(keys, want) {
		t.Errorf("the nested registry names %v, want the host's %v", keys, want)
	}
	// A registry of its own, nested in no host, names what its own registrants name
	alone := &Registry{}
	alone.Register(naming{"zeta", "alpha", "zeta"})
	if keys := alone.KeyedConfig(); !slices.Equal(keys, []string{"alpha", "zeta"}) {
		t.Errorf("a registry in no host names %v", keys)
	}
}
