package gateway

import (
	"errors"
	"strings"
	"testing"

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// TestVerboseStepsTheToolProgressOfTheChatApp verifies /verbose in a chat app: it is refused with the setting that turns it on while
// that setting is off, and for a session no chat is linked to, and once on, each call steps the chat app's tool progress from all to
// verbose, log, off, new and all again, saves the mode and says what the chat shows from the next message.
func TestVerboseStepsTheToolProgressOfTheChatApp(t *testing.T) {
	t.Setenv(gatewayconfig.Env("testapp")+"_"+strings.ToUpper(gatewayconfig.LeafProgress), "")
	g, link, _, _, cfg := routed(t)
	session := talk(t, g, link, wrote(Chat{ID: "u1", Kind: Direct}, "u1", "hi"))
	off := "/verbose is turned off for chat apps. Turn it on with /settings " + gatewayconfig.ProgressCommand + "."
	if _, err := g.Verbose(g.ctx, cfg, session); err == nil || err.Error() != off {
		t.Fatalf("/verbose with the command off = %v, want %q", err, off)
	}
	if err := cfg.Set(gatewayconfig.ProgressCommand, true); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Verbose(g.ctx, cfg, "no-such-session"); !errors.Is(err, ErrNoChat) {
		t.Errorf("/verbose for a session no chat is linked to = %v, want ErrNoChat", err)
	}
	key := gatewayconfig.Progress(link.Platform.Name)
	if got := cfg.GetString(key); got != gatewayconfig.ProgressAll {
		t.Fatalf("%s starts at %q, want %q", key, got, gatewayconfig.ProgressAll)
	}
	for _, next := range []string{gatewayconfig.ProgressVerbose, gatewayconfig.ProgressLog, gatewayconfig.ProgressOff,
		gatewayconfig.ProgressNew, gatewayconfig.ProgressAll} {
		said, err := g.Verbose(g.ctx, cfg, session)
		if err != nil {
			t.Fatalf("/verbose toward %s = %v", next, err)
		}
		if want := "Tool progress in Test App set to " + next + ": " + progressSaid(next) + ". Applies from the next message."; said != want {
			t.Errorf("/verbose said %q, want %q", said, want)
		}
		if got := cfg.GetString(key); got != next {
			t.Errorf("%s = %q after /verbose, want %q", key, got, next)
		}
	}
}
