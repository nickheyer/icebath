package status

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// saidRows reports one section holding its rows.
type saidRows []Row

func (r saidRows) Sections(context.Context, Ask) []Section { return []Section{{Name: "told", Rows: r}} }

// saidPanics is a registrant that panics.
type saidPanics struct{}

func (saidPanics) Sections(context.Context, Ask) []Section { panic("the registrant broke") }

// saidConfig returns a loaded settings folder with the default profile active.
func saidConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

func TestSaidShowsAKnownSecretOnlyAsSet(t *testing.T) {
	const key = "qopwieurtyalskdjfhgzmxncbv"
	t.Setenv("ACME_API_KEY", key)
	cfg := saidConfig(t)
	said := Said(t.Context(), cfg, saidRows{{Label: "Acme", Value: "Rejected", Notes: []string{"Last provider error: the key " + key +
		" is not valid."}}})
	if strings.Contains(said, key) {
		t.Fatalf("Said() = %q, which shows the profile's secret value", said)
	}
	if !strings.Contains(said, "**Acme**: Rejected") {
		t.Fatalf("Said() = %q, want the row", said)
	}
}

func TestSaidLeavesOutARegistrantThatPanics(t *testing.T) {
	cfg := saidConfig(t)
	said := Said(t.Context(), cfg, saidRows{{Label: "First", Value: "one"}}, saidPanics{}, saidRows{{Label: "Last", Value: "two"}})
	if said != "- **First**: one\n- **Last**: two" {
		t.Fatalf("Said() = %q, want the rows of the registrants that answered", said)
	}
}
