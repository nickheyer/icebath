package gateway

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
	a2aconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/a2a/config"
)

// What the agent sends another agent goes through the egress scrub: an assignment of a password, a bearer credential standing alone, a
// phone number and an email address are masked, the words around them stay, and nothing said stays nothing
func TestRedactedMasksWhatAnotherAgentReads(t *testing.T) {
	kept := records{cfg: gatewaytest.Config(t, a2aconfig.Register, map[string]any{})}
	const password, bearer, phone = "Zq7xLmP2kkR9vT4wB8", "Hn3cVb6NmQ1wE5rT7yU2kP9d", "+14155550123"
	said := "DB_PASSWORD=" + password + "\nThe call went out with Bearer " + bearer + "\nCall " + phone + " or mail ops@example.com."
	got := kept.redacted(said)
	for _, raw := range []string{password, bearer, phone, "ops@example.com"} {
		if strings.Contains(got, raw) {
			t.Errorf("another agent reads %q in %q", raw, got)
		}
	}
	for _, words := range []string{"DB_PASSWORD=", "Bearer [redacted]", "[redacted-email]", "Call "} {
		if !strings.Contains(got, words) {
			t.Errorf("the scrubbed text lost %q: %q", words, got)
		}
	}
	if got := kept.redacted(""); got != "" {
		t.Errorf("nothing said reads %q", got)
	}
}
