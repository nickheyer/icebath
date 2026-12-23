package credentials

import (
	"errors"
	"io/fs"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	anthropicconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// Subscription signs in with a Claude Pro or Max subscription: the browser opens the link the sign-in sends, and the user pastes back the
// code Claude shows, which works wherever the browser is.
var Subscription = credentials.SignIn{Spec: anthropicconfig.Name, Title: "Claude subscription", Type: credentials.OAuth, Run: subscription,
	Attended: true}

// SetupToken runs claude setup-token on the computer icebath runs on and relays its link and prompt, falling back to a pasted token when
// that computer has no claude program.
var SetupToken = credentials.SignIn{Spec: anthropicconfig.Name, Title: "Run claude setup-token",
	About: "Uses the claude program on the computer icebath runs on", Type: setupToken, Name: "setup-token", Run: run, Local: true,
	Attended: true}

// SetupTokenPaste takes a token made by claude setup-token on any computer.
var SetupTokenPaste = credentials.SignIn{Spec: anthropicconfig.Name, Title: "Paste a setup token",
	About: "Paste a token made by claude setup-token on any computer", Type: setupToken, Name: "setup-token-paste", Run: pasted,
	Attended: true}

// ClaudeCode links the Claude Code sign-in of the computer icebath runs on.
var ClaudeCode = credentials.SignIn{Spec: anthropicconfig.Name, Title: "Claude Code sign-in on the icebath computer",
	About: "Use the Claude Code sign-in of the computer icebath runs on", Type: "claude-code", Run: borrowed, Local: true}

// setupToken is the sign-in type of both setup-token methods.
const setupToken = "setup-token"

func subscription(p *credentials.Prompter) (credentials.Signed, error) {
	state, err := runIcebathOAuthLogin(PoolEnv{Ctx: p.Ctx, Env: p.Env}, p)
	if err != nil {
		return credentials.Signed{}, err
	}
	token, _ := state["access_token"].(string)
	if token == "" {
		if p.Ctx.Err() != nil {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		return credentials.Signed{}, errNoToken
	}
	refresh, _ := state["refresh_token"].(string)
	expires, _ := state["expires_at_ms"].(float64)
	identity, _ := state["identity"].(string)
	fields := map[string]any{anthropicconfig.Token: token, anthropicconfig.OAuthToken: nil, anthropicconfig.RefreshToken: nil, anthropicconfig.TokenExpires: nil}
	if refresh != "" {
		fields[anthropicconfig.RefreshToken], fields[anthropicconfig.TokenExpires] = refresh, int64(expires)
	}
	return credentials.Signed{Fields: fields, Identity: identity}, nil
}

// tokenFields stores a setup token while clearing any OAuth refresh fields.
func tokenFields(token string) credentials.Signed {
	return credentials.Signed{Fields: map[string]any{anthropicconfig.OAuthToken: token, anthropicconfig.Token: nil, anthropicconfig.RefreshToken: nil,
		anthropicconfig.TokenExpires: nil}}
}

// pasted asks for a token made by claude setup-token.
func pasted(p *credentials.Prompter) (credentials.Signed, error) {
	p.Say("Run claude setup-token on any computer, then paste the token it prints.")
	token, ok := p.Ask("Setup token", true)
	if !ok {
		return credentials.Signed{}, credentials.ErrCancelled
	}
	if token = strings.TrimSpace(token); token == "" {
		return credentials.Signed{}, credentials.Failed(anthropicconfig.Name, "no_token", "No setup token was entered, so no account was "+
			"added.", false, nil)
	}
	return tokenFields(token), nil
}

// run signs in with the token claude setup-token makes on the computer icebath runs on, and asks for a pasted token when that computer
// has no claude program or the program ended without a token.
func run(p *credentials.Prompter) (credentials.Signed, error) {
	token, err := RunOAuthSetupToken(PoolEnv{Ctx: p.Ctx, Env: p.Env}, p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		p.Say("%s", err.Error())
		return pasted(p)
	case err != nil:
		return credentials.Signed{}, err
	case token == "":
		if p.Ctx.Err() != nil {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		return pasted(p)
	}
	return tokenFields(token), nil
}

// borrowed creates an account backed by the Claude Code sign-in of the computer icebath runs on, resolved by the server, once that
// computer has one.
func borrowed(p *credentials.Prompter) (credentials.Signed, error) {
	env := PoolEnv{Ctx: p.Ctx, Env: p.Env}
	forgetClaudeCode(env)
	if ReadClaudeCodeCredentials(env) == nil {
		return credentials.Signed{}, credentials.Failed(anthropicconfig.Name, "claude_code_missing", "No Claude Code sign-in was found on "+
			"the computer icebath runs on. Sign in to Claude Code there, or choose another way.", false, nil)
	}
	return credentials.Signed{Fields: map[string]any{providerconfig.Program: claudeCode}}, nil
}
