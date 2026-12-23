package access

import (
	"slices"
	"testing"

	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
)

// TestAllowedListsWhatASenderMayRunWhereCommandsAreRestricted verifies that a chat without command restrictions limits nobody, that a
// sender a restricted chat does not make an admin carries /help, /whoami and the commands granted to them, and that a command admin
// there is limited to nothing.
func TestAllowedListsWhatASenderMayRunWhereCommandsAreRestricted(t *testing.T) {
	a, cfg, _, _ := setup(t)
	if got := a.Allowed(cfg, direct("2")); got != nil {
		t.Fatalf("Allowed in a chat without command restrictions = %v, want nil", got)
	}
	set(t, cfg, accessconfig.Of(telegram, accessconfig.CommandAdmins), []string{"1"})
	set(t, cfg, accessconfig.Of(telegram, accessconfig.UserCommands), []string{"/status"})
	if got := a.Allowed(cfg, direct("2")); !slices.Equal(got, []string{"help", "whoami", "status"}) {
		t.Errorf("Allowed for a restricted sender = %v, want [help whoami status]", got)
	}
	if got := a.Allowed(cfg, direct("1")); got != nil {
		t.Errorf("Allowed for a command admin = %v, want nil", got)
	}
	if got := a.Allowed(cfg, Request{Platform: "", User: "2"}); !slices.Equal(got, []string{"help", "whoami"}) {
		t.Errorf("Allowed on an unnamed chat app = %v, want [help whoami]", got)
	}
}
