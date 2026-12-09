package secrets

import (
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Values the stores supply a profile are masked by every scrub from the moment they are kept, before the settings are told they changed,
// a later fetch replaces them, and deleting the profile leaves none of them masked for it
func TestKeptValuesArePublishedAsSecretSources(t *testing.T) {
	h, cfg, _ := stores(t, keeping)
	profile := cfg.Profile()
	t.Cleanup(func() { redact.Publish(profile, redact.SourcesOrigin, map[string]string{}, redact.Least) })
	const first, second = "Zq7xLmP2kkR9vT4wB8", "Hn3cVb6NmQ1wE5rT7y"
	// The first fetch tells the settings of what the stores hold already, so it is done before anything listens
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
		t.Fatalf("the value a sync set is not masked: %q", redact.Sources(profile))
	}
	mu.Lock()
	told := slices.Clone(heard)
	mu.Unlock()
	if len(told) != 1 || !slices.Contains(told[0], first) {
		t.Fatalf("the settings were told before the value was masked, or not told: %q", told)
	}

	h.Export(cfg, "keeper", map[string]string{"API_KEY": second})
	if sources := redact.Sources(profile); !slices.Contains(sources, second) || slices.Contains(sources, first) {
		t.Fatalf("a later sync left the masked values %q", sources)
	}

	if err := h.Delete(profile); err != nil {
		t.Fatal(err)
	}
	if sources := redact.Sources(profile); len(sources) > 0 {
		t.Fatalf("the deleted profile still has the values %q masked", sources)
	}
}

// A store whose fetch failed keeps what it set the time before, as an outage is no revocation, while a variable another store set in the
// fetch keeps that store's value and a store no longer enabled keeps nothing
func TestAFailedFetchKeepsWhatTheStoreSetBefore(t *testing.T) {
	before := Report{Values: map[string]string{"VENDOR_TOKEN": "mxq7Tpl2vRw9Kd", "OTHER_SECRET": "old-other-value", "GONE_TOKEN": "Zr4kWq8mNp2x"},
		Applied: map[string]Applied{"VENDOR_TOKEN": {Source: "vault"}, "OTHER_SECRET": {Source: "vault"}, "GONE_TOKEN": {Source: "removed"}}}
	now := Report{Sources: []SourceReport{{Name: "cmd"}, {Name: "vault", Result: Failed("The vault did not answer.", Timeout)}},
		Values: map[string]string{"OTHER_SECRET": "Zr4kWq8mNp2x"}, Applied: map[string]Applied{"OTHER_SECRET": {Source: "cmd"}}}
	got := carried(before, now)
	if want := map[string]string{"VENDOR_TOKEN": "mxq7Tpl2vRw9Kd", "OTHER_SECRET": "Zr4kWq8mNp2x"}; !maps.Equal(got.Values, want) {
		t.Fatalf("the fetch keeps %v, not %v", got.Values, want)
	}
	if got.Applied["VENDOR_TOKEN"].Source != "vault" || got.Applied["OTHER_SECRET"].Source != "cmd" {
		t.Fatalf("the fetch says the variables came from %v", got.Applied)
	}
}

// What is masked is each value as a program of the profile gets it: a credential without its characters outside ASCII, and the value the
// profile had already for a variable a store supplied that was kept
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
		t.Fatalf("the masked values are %q", sources)
	}
}
