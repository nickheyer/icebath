package access

import (
	"testing"

	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
)

// Text that turns into a command after the sender was admitted, as a transcribed room recording or a claimed voice note does, meets
// the command restrictions that typed text from the same sender meets: a command the sender may not run is refused, /whoami is
// answered, a command every sender may run passes, and an admin runs anything.
func TestAuthorizeRestrictsTextThatBecameACommand(t *testing.T) {
	a, cfg, _, _ := setup(t)
	set(t, cfg, accessconfig.Of(telegram, accessconfig.AllowFrom), []string{"1", "2"})
	set(t, cfg, accessconfig.Of(telegram, accessconfig.CommandAdmins), []string{"1"})
	spoken := direct("2")
	spoken.Text = "hello"
	admitted := verdict(t, a, cfg, spoken, Allow)
	spoken.Text = "/restart now"
	if got := a.Authorize(cfg, spoken, admitted); got.Verdict != Refuse || got.Reply == "" {
		t.Fatalf("Authorize(/restart from a restricted sender) = %+v, want a refusal with a reply", got)
	}
	spoken.Text = "/whoami"
	if got := a.Authorize(cfg, spoken, admitted); got.Verdict != Answer || got.Reply == "" {
		t.Fatalf("Authorize(/whoami) = %+v, want an answer", got)
	}
	spoken.Text = "/help"
	if got := a.Authorize(cfg, spoken, admitted); got.Verdict != Allow || len(got.Commands) == 0 {
		t.Fatalf("Authorize(/help from a restricted sender) = %+v, want allowed with the commands they may run", got)
	}
	admin := direct("1")
	admin.Text = "hello"
	allowed := verdict(t, a, cfg, admin, Allow)
	admin.Text = "/restart now"
	if got := a.Authorize(cfg, admin, allowed); got.Verdict != Allow {
		t.Fatalf("Authorize(/restart from an admin) = %+v, want allowed", got)
	}
}
