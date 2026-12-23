package credentials

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	anthropicconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// early is the lead time before token expiry when icebath refreshes its own OAuth token.
const early = 5 * time.Minute

// claudeCode is the source identifier for borrowed Claude Code credentials.
const claudeCode = "Claude Code"

type source struct{}

func Register(registry *credentials.Registry) {
	registry.Register(source{})
}

// Env constructs a PoolEnv from an account.
func Env(account credentials.Account) PoolEnv {
	return PoolEnv{Account: account.Fields, Provider: account.Provider.Settings, Ignores: account.Ignores}
}

// Credential resolves an account's credential from saved OAuth tokens, API keys, environment variables, or Claude Code.
func (source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != anthropicconfig.Name {
		return credentials.Credential{}, false
	}
	if account.Name == "" {
		return outside(account)
	}
	fields := account.Fields
	if token := strings.TrimSpace(fields.GetString(anthropicconfig.Token)); credentials.Usable(token) {
		credential := credentials.Credential{APIKey: token, Auth: provider.AuthOAuth, Origin: credentials.Saved}
		if ms := int64(fields.GetInt(anthropicconfig.TokenExpires)); ms > 0 && strings.TrimSpace(fields.GetString(anthropicconfig.RefreshToken)) != "" {
			credential.Expires = time.UnixMilli(ms)
		}
		return credential, true
	}
	if token := strings.TrimSpace(fields.GetString(anthropicconfig.OAuthToken)); credentials.Usable(token) {
		return credentials.Credential{APIKey: token, Auth: provider.AuthOAuth, Origin: credentials.Saved, Identity: credentials.Fingerprint(token)}, true
	}
	if found, ok := account.Lookup(anthropicconfig.APIKey); ok {
		return keyed(found), true
	}
	if account.Program() != claudeCode {
		return credentials.Credential{}, false
	}
	return borrowedSignIn(Env(account))
}

// outside resolves a credential without a named account from environment variables, or from Claude Code when the provider is configured.
func outside(account credentials.Account) (credentials.Credential, bool) {
	if account.Name == "" && account.Provider.Settings.Prefix() == "" {
		if found, ok := account.Lookup("", anthropicconfig.TokenEnv, anthropicconfig.OAuthTokenEnv, anthropicconfig.APIKeyEnv); ok {
			return keyed(found), true
		}
		return credentials.Credential{}, false
	}
	env := Env(account)
	token := ResolveAnthropicToken(env)
	if token == "" {
		return credentials.Credential{}, false
	}
	for _, variable := range []string{anthropicconfig.TokenEnv, anthropicconfig.OAuthTokenEnv, anthropicconfig.APIKeyEnv} {
		if found, ok := account.Lookup("", variable); ok && strings.TrimSpace(found.APIKey) == token {
			return keyed(found), true
		}
	}
	return claudeCodeCredential(env, token), true
}

// keyed sets the auth kind and identity fingerprint for a stored API key or static token.
func keyed(found credentials.Credential) credentials.Credential {
	found.Auth = auth(found.APIKey)
	if found.Auth == provider.AuthOAuth {
		found.Identity = credentials.Fingerprint(found.APIKey)
	}
	return found
}

// borrowedSignIn resolves a credential from local Claude Code credentials.
func borrowedSignIn(env PoolEnv) (credentials.Credential, bool) {
	token := resolveClaudeCodeTokenFromCredentials(env, nil)
	if token == "" {
		return credentials.Credential{}, false
	}
	return claudeCodeCredential(env, token), true
}

// claudeCodeCredential builds a Credential from Claude Code credentials, resolving expiry and account identity.
func claudeCodeCredential(env PoolEnv, token string) credentials.Credential {
	credential := credentials.Credential{APIKey: token, Auth: auth(token), Origin: credentials.External, Source: claudeCode}
	creds := ReadClaudeCodeCredentials(env)
	if ms, ok := anyFloat(creds["expiresAt"]); ok && ms > 0 {
		credential.Expires = time.UnixMilli(int64(ms))
	}
	credential.Identity = cmp.Or(extractAnthropicIdentity(creds), claudeCodeAccount(env), credentials.Fingerprint(credentials.Text(creds["refreshToken"])),
		credentials.Fingerprint(token))
	return credential
}

// Cached Claude Code account identifiers keyed by .claude.json path.
var claudeAccounts credentials.Files[string]

// claudeCodeAccount reads the email or UUID from Claude Code's .claude.json file.
func claudeCodeAccount(env PoolEnv) string {
	var path string
	if dir := env.getenv(claudeConfigEnv); dir != "" {
		path = filepath.Join(fsx.ExpandHome(dir), ".claude.json")
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			home = os.Getenv("HOME")
		}
		path = filepath.Join(home, ".claude.json")
	}
	return claudeAccounts.Read(path, func() string {
		raw, err := os.ReadFile(path)
		if err != nil {
			return ""
		}
		var state struct {
			Account struct {
				Email string `json:"emailAddress"`
				ID    string `json:"accountUuid"`
			} `json:"oauthAccount"`
		}
		if json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &state) != nil {
			return ""
		}
		return cmp.Or(strings.TrimSpace(state.Account.Email), strings.TrimSpace(state.Account.ID))
	})
}

// auth classifies token as OAuth or API key.
func auth(token string) provider.AuthKind {
	if IsAnthropicOAuthToken(token) {
		return provider.AuthOAuth
	}
	return provider.AuthAPIKey
}

// Why explains why a Claude Code-backed account is missing a usable credential.
func (source) Why(account credentials.Account) (string, bool) {
	if account.Spec() != anthropicconfig.Name || account.Name == "" && account.Provider.Settings.Prefix() == "" || account.Name != "" && account.Program() != claudeCode {
		return "", false
	}
	env := Env(account)
	label := account.Provider.Label()
	path := ClaudeCodeCredentialsPath(env)
	switch {
	case account.Name == "" && account.Ignores(claudeCode):
		return "", false
	case account.Ignores(claudeCode):
		return "This account uses Claude Code credentials, which are currently disabled for " + label + ".", true
	case ReadClaudeCodeCredentials(env) != nil:
		return "Claude Code credentials at " + path + " expired and could not be refreshed. Run claude on the computer icebath runs on to " +
			"sign in again.", true
	case account.Name == "":
		return "", false
	}
	return "No Claude Code credentials found at " + path + ". Run claude on the computer icebath runs on to sign in, then try again.", true
}

// Due reports whether the account's OAuth token needs renewal.
func (s source) Due(account credentials.Account) bool {
	if account.Spec() != anthropicconfig.Name {
		return false
	}
	if account.Name == "" || account.Program() == claudeCode {
		return s.borrows(account) && claudeCodeDue(Env(account))
	}
	if strings.TrimSpace(account.Fields.GetString(anthropicconfig.RefreshToken)) == "" {
		return false
	}
	expires := int64(account.Fields.GetInt(anthropicconfig.TokenExpires))
	return time.Now().Add(early).UnixMilli() >= expires
}

// borrows reports whether the account resolves to an external Claude Code credential.
func (s source) borrows(account credentials.Account) bool {
	credential, ok := s.Credential(account)
	return ok && credential.Origin == credentials.External
}

// Rotates reports whether the account stores a single-use refresh token that cannot be shared across profiles.
func (source) Rotates(account credentials.Account) bool {
	return account.Spec() == anthropicconfig.Name && account.Name != "" && account.Fields.GetString(anthropicconfig.RefreshToken) != ""
}

// Renew refreshes the account's own OAuth token or the borrowed Claude Code credential.
func (s source) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if account.Spec() != anthropicconfig.Name {
		return false, nil
	}
	env := Env(account)
	env.Ctx = ctx
	refresh := strings.TrimSpace(account.Fields.GetString(anthropicconfig.RefreshToken))
	if account.Name == "" || account.Program() == claudeCode {
		// Never refresh static env tokens, and only refresh Claude Code credentials when actively borrowed.
		if !s.borrows(account) {
			return false, nil
		}
		forgetClaudeCode(env)
		creds := ReadClaudeCodeCredentials(env)
		if creds == nil || anyString(creds["refreshToken"]) == "" {
			return false, nil
		}
		creds["expiresAt"] = float64(0)
		if _, err := refreshClaudeCodeOAuthToken(env, creds); err != nil {
			var failure *credentials.AuthError
			if errors.As(err, &failure) {
				failure.Message = "Could not refresh Claude Code credentials. Sign in to Claude Code again, or add an Anthropic account in /providers for " +
					account.Provider.Label() + "."
				return true, failure
			}
			return true, credentials.Failed(anthropicconfig.Name, "refresh_failed", "Could not refresh Claude Code credentials. Sign in to Claude Code again, "+
				"or add an Anthropic account in /providers for "+account.Provider.Label()+".", false, err)
		}
		return true, nil
	}
	if refresh == "" {
		return false, nil
	}
	state, err := RefreshAnthropicOAuthPure(env, refresh, true)
	if err != nil {
		if IsTerminalAnthropicRefreshError(err) {
			return true, credentials.Failed(anthropicconfig.Name, "invalid_grant", "This Anthropic sign-in is no longer valid and has been removed from rotation. "+
				credentials.Relogin(account.Provider.Label()), true, err)
		}
		return true, err
	}
	expires, _ := state["expires_at_ms"].(float64)
	return true, account.Rewrite(map[string]any{anthropicconfig.Token: anyString(state["access_token"]),
		anthropicconfig.RefreshToken: anyString(state["refresh_token"]), anthropicconfig.TokenExpires: int64(expires)})
}

// errNoToken indicates an incomplete sign-in flow.
var errNoToken = errors.New("Sign-in did not complete, so no account was added. Try again.")

// SignIns returns the sign-in flows for Anthropic accounts.
func (source) SignIns() []credentials.SignIn {
	return []credentials.SignIn{Subscription, SetupToken, SetupTokenPaste, ClaudeCode}
}
