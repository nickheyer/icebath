package gateway

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/gateway/gatewaytest"
	a2aconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
)

// TestRedactedMasksWhatAnotherAgentReads verifies that outbound egress scrubbing redacts secrets, bearer tokens, phones, and emails.
func TestRedactedMasksWhatAnotherAgentReads(t *testing.T) {
	kept := records{cfg: gatewaytest.Config(t, a2aconfig.Register, map[string]any{})}
	const password, bearer, phone = "Zq7xLmP2kkR9vT4wB8", "Hn3cVb6NmQ1wE5rT7yU2kP9d", "+14155550123"
	said := "DB_PASSWORD=" + password + "\nThe call went out with Bearer " + bearer + "\nCall " + phone + " or mail ops@example.com."
	got := kept.redacted(said)
	for _, raw := range []string{password, bearer, phone, "ops@example.com"} {
		if strings.Contains(got, raw) {
			t.Errorf("redacted output leaked %q in %q", raw, got)
		}
	}
	for _, words := range []string{"DB_PASSWORD=", "Bearer [redacted]", "[redacted-email]", "Call "} {
		if !strings.Contains(got, words) {
			t.Errorf("redacted output lost %q: %q", words, got)
		}
	}
	if got := kept.redacted(""); got != "" {
		t.Errorf("redacted(\"\") = %q, want empty", got)
	}
}
