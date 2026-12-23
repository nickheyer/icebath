package runner

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Verify a delivery to a file whose process died partway through appending it is delivered whole when it is retried: the marker that
// tells a retry the delivery is already in the file comes after the text, so a cut delivery has no marker and is appended again, with
// its heading on a line of its own after the cut text.
func TestAFileDeliveryCutShortIsDeliveredWholeOnRetry(t *testing.T) {
	cfg := config.New(t.TempDir())
	stores := sessions.New(cfg, nil)
	host := runner.New(cfg, &tools.Registry{}, &stores.Registry, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		host.Close()
		stores.Close()
		cfg.Close()
	})
	tgt := targets{registry: &host.Registry}
	if err := os.MkdirAll(cfg.ProfileDir(cfg.Profile()), 0o700); err != nil {
		t.Fatal(err)
	}
	const text = "The first half of the digest. The second half of the digest."
	delivery := runner.Delivery{ID: "d1", Title: "Digest", Text: text}
	target := filepath.Join(cfg.ProfileDir(cfg.Profile()), "digest.md")
	if err := tgt.file(t.Context(), cfg, target, delivery); err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	cut := bytes.Index(written, []byte(" The second half"))
	if cut < 0 {
		t.Fatalf("the delivered file %q does not hold the text", written)
	}
	if err := os.WriteFile(target, written[:cut], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := tgt.file(t.Context(), cfg, target, delivery); err != nil {
		t.Fatal(err)
	}
	retried, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(retried), text) {
		t.Errorf("a delivery cut short and retried left %q, want the whole text in the file", retried)
	}
	if !strings.Contains(string(retried), "\n## Digest") {
		t.Errorf("a delivery retried after a cut one left %q, want its heading on a line of its own", retried)
	}
	if err := tgt.file(t.Context(), cfg, target, delivery); err != nil {
		t.Fatal(err)
	}
	if again, _ := os.ReadFile(target); !bytes.Equal(again, retried) {
		t.Errorf("a delivery retried after it was delivered whole was appended again: %q", again)
	}
}
