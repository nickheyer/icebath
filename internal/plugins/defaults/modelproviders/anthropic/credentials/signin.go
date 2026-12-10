package credentials

import (
	"errors"
	"io/fs"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	anthropicconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// Subscription signs in with a Claude Pro or Max subscription via browser and code paste.
var Subscription = credentials.SignIn{Spec: anthropicconfig.Name, Title: "Claude subscription", Type: credentials.OAuth, Run: subscription}

// Pasted accepts a token copied from claude setup-token.
var Pasted = credentials.SignIn{Spec: anthropicconfig.Name, Title: "Setup token from claude setup-token", Type: setupToken, Run: pasted}

// SetupToken runs claude setup-token in the terminal, falling back to manual paste if the CLI is missing.
var SetupToken = credentials.SignIn{Spec: anthropicconfig.Name, Title: "Setup token from claude setup-token", Type: setupToken, Run: run}

// ClaudeCode links the local Claude Code sign-in on this machine.
var ClaudeCode = credentials.SignIn{Spec: anthropicconfig.Name, Title: "Claude Code sign-in on this computer", Type: "claude-code", Run: borrowed}

// setupToken is the auth add --type identifier for setup tokens.
const setupToken = "setup-token"

func subscription(p *credentials.Prompter) (credentials.Signed, error) {
	state, err := runIcebathOAuthLogin(PoolEnv{Ctx: p.Ctx, Env: p.Env}, p.Out, func(label string) (string, bool) { return p.Ask(label, false) },
		func(link string) {
			if p.Show != nil {
				p.Show(link, "")
			}
		}, p.Open, p.Browser)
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

func pasted(p *credentials.Prompter) (credentials.Signed, error) {
	p.Say("Run claude setup-token, then paste the token it prints.")
	token, ok := p.Ask("Token: ", true)
	if !ok {
		return credentials.Signed{}, credentials.ErrCancelled
	}
	if token = strings.TrimSpace(token); token == "" {
		return credentials.Signed{}, errors.New("No token entered, so no account was added.")
	}
	return tokenFields(token), nil
}

func run(p *credentials.Prompter) (credentials.Signed, error) {
	token, err := RunOAuthSetupToken(PoolEnv{Ctx: p.Ctx, Env: p.Env})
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
		p.Say("claude setup-token did not save a token. Paste the printed token.")
		return pasted(p)
	}
	return tokenFields(token), nil
}

// borrowed creates an account backed by the local Claude Code sign-in, resolved by the server.
func borrowed(*credentials.Prompter) (credentials.Signed, error) {
	return credentials.Signed{Fields: map[string]any{providerconfig.Program: claudeCode}}, nil
}
