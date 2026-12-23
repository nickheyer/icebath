package credentials

import (
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// TestClaudeCodeWayNeedsASignInOnTheIcebathComputer verifies that the Claude Code way fails with a sentence that names the computer
// icebath runs on while that computer has no Claude Code sign-in, and borrows the sign-in once it is there.
func TestClaudeCodeWayNeedsASignInOnTheIcebathComputer(t *testing.T) {
	folder := t.TempDir()
	p := &credentials.Prompter{Ctx: t.Context(), Out: io.Discard, Env: func(name string) string {
		if name == claudeConfigEnv {
			return folder
		}
		return ""
	}}
	if _, err := ClaudeCode.Run(p); err == nil || !strings.Contains(err.Error(), "on the computer icebath runs on") {
		t.Fatalf("Claude Code way without a sign-in err = %v, want a sentence naming the computer icebath runs on", err)
	}
	if err := os.WriteFile(filepath.Join(folder, ".credentials.json"),
		[]byte(`{"claudeAiOauth":{"accessToken":"sk-test-access","refreshToken":"sk-test-refresh","expiresAt":0}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	signed, err := ClaudeCode.Run(p)
	if err != nil {
		t.Fatalf("Claude Code way with a sign-in err = %v", err)
	}
	if signed.Fields[providerconfig.Program] != claudeCode {
		t.Fatalf("Claude Code way fields = %v, want the account to borrow the Claude Code sign-in", signed.Fields)
	}
}

// TestPastedSetupTokenIsAskedAsASecret verifies that the pasted setup token way asks for the token as a secret, refuses an empty answer
// with a whole sentence, and saves the token it is given.
func TestPastedSetupTokenIsAskedAsASecret(t *testing.T) {
	answer := ""
	asked := false
	p := &credentials.Prompter{Ctx: t.Context(), Out: io.Discard, Ask: func(label string, secret bool) (string, bool) {
		asked = secret
		return answer, true
	}}
	if _, err := SetupTokenPaste.Run(p); err == nil || !strings.HasSuffix(err.Error(), ".") || !asked {
		t.Fatalf("empty pasted token err = %v (asked as a secret: %t), want a whole sentence after a secret question", err, asked)
	}
	answer = "sk-test-setup-token"
	signed, err := SetupTokenPaste.Run(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := signed.Fields["oauth_token"]; got != answer {
		t.Fatalf("pasted setup token saved %v, want %q", got, answer)
	}
}

// TestASubscriptionAnswerOfAnotherSignInIsRefused verifies that the Claude subscription sign-in refuses a pasted code or address with
// another sign-in's state, or with none, before anything it carries is used, the provider's error included: it asks again once, then
// ends refused as another sign-in's, and nothing is sent to Claude.
func TestASubscriptionAnswerOfAnotherSignInIsRefused(t *testing.T) {
	const callback = "https://console.anthropic.com/oauth/code/callback"
	for _, stray := range []string{"the-code#other-state", "the-code", callback + "?code=the-code",
		callback + "?error=access_denied&state=other-state"} {
		shown, asked := "", 0
		p := &credentials.Prompter{Ctx: t.Context(), Out: io.Discard,
			Show: func(link, _ string) { shown = link },
			Ask: func(string, bool) (string, bool) {
				asked++
				return stray, true
			}}
		_, err := Subscription.Run(p)
		refused, ok := errors.AsType[*credentials.AuthError](err)
		if !ok || refused.Code != "state_mismatch" || asked != 2 {
			t.Fatalf("answer %q gave %v after %d questions, want it refused as another sign-in's after asking twice", stray, err, asked)
		}
		if link, err := url.Parse(shown); err != nil || link.Query().Get("state") == "" {
			t.Fatalf("the sign-in showed %q, want a link that carries its state", shown)
		}
	}
}
