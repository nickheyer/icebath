package secrets

import (
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// Verify that fetched secrets are registered for redaction before config freshness listeners run,
// updated on subsequent syncs, and cleared on profile deletion.
func TestKeptValuesArePublishedAsSecretSources(t *testing.T) {
	h, cfg, _ := stores(t, keeping)
	profile := cfg.Profile()
	t.Cleanup(func() { redact.Publish(profile, redact.SourcesOrigin, map[string]string{}, redact.Least) })
	const first, second = "Zq7xLmP2kkR9vT4wB8", "Hn3cVb6NmQ1wE5rT7y"
	// Run the initial fetch before registering listeners.
	h.scoped(cfg)
	cfg.Dotenv()
	var mu sync.Mutex
	var heard [][]string
	stop := cfg.Fresh(func(told string) {
		if told != profile {
			return
		}
		mu.Lock()
		heard = append(heard, redact.Sources(profile))
		mu.Unlock()
	})
	defer stop()

	h.Export(cfg, "keeper", map[string]string{"API_KEY": first})
	if !slices.Contains(redact.Sources(profile), first) {
		t.Fatalf("synced value is not masked: %q", redact.Sources(profile))
	}
	mu.Lock()
	told := slices.Clone(heard)
	mu.Unlock()
	if len(told) != 1 || !slices.Contains(told[0], first) {
		t.Fatalf("config notified before value was masked, or not notified: %q", told)
	}

	h.Export(cfg, "keeper", map[string]string{"API_KEY": second})
	if sources := redact.Sources(profile); !slices.Contains(sources, second) || slices.Contains(sources, first) {
		t.Fatalf("subsequent sync left unexpected masked values: %q", sources)
	}

	if err := h.Delete(profile); err != nil {
		t.Fatal(err)
	}
	if sources := redact.Sources(profile); len(sources) > 0 {
		t.Fatalf("deleted profile still has masked values: %q", sources)
	}
}

// Verify that a failed store fetch retains previously applied values unless overwritten by another store or disabled.
func TestAFailedFetchKeepsWhatTheStoreSetBefore(t *testing.T) {
	before := Report{Values: map[string]string{"VENDOR_TOKEN": "mxq7Tpl2vRw9Kd", "OTHER_SECRET": "old-other-value", "GONE_TOKEN": "Zr4kWq8mNp2x"},
		Applied: map[string]Applied{"VENDOR_TOKEN": {Source: "vault"}, "OTHER_SECRET": {Source: "vault"}, "GONE_TOKEN": {Source: "removed"}}}
	now := Report{Sources: []SourceReport{{Name: "cmd"}, {Name: "vault", Result: Failed("Vault did not respond.", Timeout)}},
		Values: map[string]string{"OTHER_SECRET": "Zr4kWq8mNp2x"}, Applied: map[string]Applied{"OTHER_SECRET": {Source: "cmd"}}}
	got := carried(before, now)
	if want := map[string]string{"VENDOR_TOKEN": "mxq7Tpl2vRw9Kd", "OTHER_SECRET": "Zr4kWq8mNp2x"}; !maps.Equal(got.Values, want) {
		t.Fatalf("got values %v, want %v", got.Values, want)
	}
	if got.Applied["VENDOR_TOKEN"].Source != "vault" || got.Applied["OTHER_SECRET"].Source != "cmd" {
		t.Fatalf("got applied sources %v", got.Applied)
	}
}

// Verify that masked values match the sanitized values seen by profile programs (non-ASCII stripped, existing local values preserved).
func TestKeptValuesAreMaskedAsTheProfileReadsThem(t *testing.T) {
	h, cfg, _ := stores(t, keeping)
	profile := cfg.Profile()
	t.Cleanup(func() { redact.Publish(profile, redact.SourcesOrigin, map[string]string{}, redact.Least) })
	s := &scope{report: Report{Sources: []SourceReport{{Name: "keeper", Existing: []string{"DB_PASSWORD"}}},
		Values:  map[string]string{"SERVICE_TOKEN": "Zq7xLmP2kk" + string(rune(0x2019)) + "R9vT4wB8"},
		Applied: map[string]Applied{"SERVICE_TOKEN": {Source: "keeper"}}}}
	s.keep(h, cfg, map[string]string{"DB_PASSWORD": "correcthorse-shell"})
	sources := redact.Sources(profile)
	if !slices.Contains(sources, "Zq7xLmP2kkR9vT4wB8") || !slices.Contains(sources, "correcthorse-shell") {
		t.Fatalf("got masked values %q", sources)
	}
}
