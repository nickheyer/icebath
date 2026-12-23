package credentials

import (
	"context"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// TestABrowserSignInListensThroughThePrompter verifies that the ChatGPT sign-in asked to use the browser listens through the prompter,
// so a pasted or relayed return reaches its listener, and sends the link to open with that listener as its redirect. The client relays
// the browser's return, so the flow waits even when another program holds the port on this computer.
func TestABrowserSignInListensThroughThePrompter(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var back *credentials.Callback
	opened := ""
	p := &credentials.Prompter{Ctx: ctx, Out: io.Discard, Relayed: true, Options: map[string]string{"browser": "true"},
		Opened: func(listener *credentials.Callback) { back = listener },
		Show:   func(string, string) {},
		Open: func(link string) error {
			opened = link
			cancel()
			return nil
		}}
	if _, err := SignIn().Run(p); !credentials.Cancelled(err) {
		t.Fatalf("browser sign-in ended with %v, want it cancelled while it waits for the browser", err)
	}
	link, err := url.Parse(opened)
	if err != nil || back == nil || link.Query().Get("redirect_uri") != back.Redirect {
		t.Fatalf("browser sign-in opened %q (listener told: %t), want a link back to the listener opened through the prompter", opened,
			back != nil)
	}
}

// TestTheCodexWayNeedsASignInOnTheIcebathComputer verifies that the Codex CLI way fails with a sentence naming the computer icebath runs
// on while that computer has no Codex CLI sign-in, and borrows the sign-in once it is there.
func TestTheCodexWayNeedsASignInOnTheIcebathComputer(t *testing.T) {
	home := t.TempDir()
	p := &credentials.Prompter{Ctx: t.Context(), Out: io.Discard, Env: func(name string) string {
		if name == "CODEX_HOME" {
			return home
		}
		return ""
	}}
	if _, err := Borrowed.Run(p); err == nil || !strings.Contains(err.Error(), "on the computer icebath runs on") {
		t.Fatalf("Codex CLI way without a sign-in err = %v, want a sentence naming the computer icebath runs on", err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"tokens":{"access_token":"tok-a","refresh_token":"ref-a"}}`),
		0o600); err != nil {
		t.Fatal(err)
	}
	signed, err := Borrowed.Run(p)
	if err != nil || signed.Fields[providerconfig.Program] != CodexCLI {
		t.Fatalf("Codex CLI way with a sign-in = (%v, %v), want the account to borrow the Codex CLI sign-in", signed.Fields, err)
	}
}
