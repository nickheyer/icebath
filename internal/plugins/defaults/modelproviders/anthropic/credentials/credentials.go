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

	"github.com/nickheyer/icebath/v2/internal/credentials"
	anthropicconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/anthropic/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How long before its expiry a sign-in of icebath's own is renewed
const early = 5 * time.Minute

// Program a borrowed sign-in comes from, as its source reads and as an account that uses it names it
const claudeCode = "Claude Code"

type source struct{}

func Register(registry *credentials.Registry) {
	registry.Register(source{})
}

// Environment of the credential functions for the account
func Env(account credentials.Account) PoolEnv {
	return PoolEnv{Account: account.Fields, Provider: account.Provider.Settings, Ignores: account.Ignores}
}

// Credential of an account: its own sign-in, a setup token, an API key, the key in the variable it reads, or the sign-in of Claude Code on
// this computer for an account that uses that. Outside the accounts: a token or key in the variables Claude Code reads, otherwise the
// sign-in of Claude Code on this computer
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
		if ms := int64(fields.GetInt(anthropicconfig.TokenExpires)); ms > 0 && fields.GetString(anthropicconfig.RefreshToken) != "" {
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

// Credential outside the accounts: the token or key in the variables Claude Code reads, Claude Code's renewable sign-in over a static token
// it holds too, otherwise the sign-in of Claude Code on this computer
func outside(account credentials.Account) (credentials.Credential, bool) {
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

// Credential of a key kept in an account or read from a variable: a sign-in or setup token, which nothing renews, is its own principal, and
// an API key names none
func keyed(found credentials.Credential) credentials.Credential {
	found.Auth = auth(found.APIKey)
	if found.Auth == provider.AuthOAuth {
		found.Identity = credentials.Fingerprint(found.APIKey)
	}
	return found
}

// The sign-in of Claude Code on this computer as it keeps it, one run out included while it can be renewed
func borrowedSignIn(env PoolEnv) (credentials.Credential, bool) {
	token := resolveClaudeCodeTokenFromCredentials(env, nil)
	if token == "" {
		return credentials.Credential{}, false
	}
	return claudeCodeCredential(env, token), true
}

// Credential of a token of the sign-in of Claude Code, with when that sign-in runs out and who it is of: the account its record or Claude
// Code's state file names, which stays through every renewal, otherwise its refresh token, otherwise the token itself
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

// What Claude Code's state file names the account of its sign-in by, by the path of the file, read again once the file changes
var claudeAccounts credentials.Files[string]

// Account of the sign-in of Claude Code as Claude Code's state file names it: its email, otherwise its id. The file is .claude.json in the
// folder CLAUDE_CONFIG_DIR names, otherwise in the home folder. Empty when the file names none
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

// How a token signs in: a sign-in or setup token, otherwise an API key
func auth(token string) provider.AuthKind {
	if IsAnthropicOAuthToken(token) {
		return provider.AuthOAuth
	}
	return provider.AuthAPIKey
}

// Why an account that uses the sign-in of Claude Code has no credential, or the credential outside the accounts lacks it: the setting that
// turns it off, the provider leaving it out, no sign-in where Claude Code keeps it, or one that ran out and could not be renewed. Nothing to
// say outside the accounts while Claude Code was never signed in here, or is left out on purpose
func (source) Why(account credentials.Account) (string, bool) {
	if account.Spec() != anthropicconfig.Name || account.Name != "" && account.Program() != claudeCode {
		return "", false
	}
	env := Env(account)
	label := account.Provider.Label()
	path := ClaudeCodeCredentialsPath(env)
	switch {
	case account.Name == "" && account.Ignores(claudeCode):
		return "", false
	case account.Ignores(claudeCode):
		return "It uses the sign-in of Claude Code, which " + label + " leaves out until you turn it on again.", true
	case ReadClaudeCodeCredentials(env) != nil:
		return "The sign-in of Claude Code in " + path + " ran out and could not be renewed. Sign in again with `claude`, then try again.", true
	case account.Name == "":
		return "", false
	}
	return "It uses the sign-in of Claude Code, and none was found in " + path + ". Sign in with `claude`, then try again.", true
}

// Whether the account's own sign-in expires within five minutes and keeps the refresh token that renews it, or the credential it takes is the
// sign-in of Claude Code, run out with the refresh token that renews it
func (s source) Due(account credentials.Account) bool {
	if account.Spec() != anthropicconfig.Name {
		return false
	}
	if account.Name == "" || account.Program() == claudeCode {
		return s.borrows(account) && claudeCodeDue(Env(account))
	}
	if account.Fields.GetString(anthropicconfig.RefreshToken) == "" {
		return false
	}
	return time.Now().Add(early).UnixMilli() >= int64(account.Fields.GetInt(anthropicconfig.TokenExpires))
}

// Whether the credential the account takes is the sign-in of Claude Code, rather than a key or token of a variable
func (s source) borrows(account credentials.Account) bool {
	credential, ok := s.Credential(account)
	return ok && credential.Origin == credentials.External
}

// Whether the account holds its own sign-in, whose refresh token renews it once, so a copy in another profile can't share it
func (source) Rotates(account credentials.Account) bool {
	return account.Spec() == anthropicconfig.Name && account.Name != "" && account.Fields.GetString(anthropicconfig.RefreshToken) != ""
}

// Renews the account's own sign-in with its refresh token, or the borrowed Claude Code sign-in it or the credential outside the accounts
// uses, writing that one back where Claude Code keeps it. An account with neither has nothing to renew
func (s source) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if account.Spec() != anthropicconfig.Name {
		return false, nil
	}
	env := Env(account)
	env.Ctx = ctx
	refresh := account.Fields.GetString(anthropicconfig.RefreshToken)
	if account.Name == "" || account.Program() == claudeCode {
		// A key or token of a variable is never renewed, and the sign-in of Claude Code is spent only when it is what the account takes
		if !s.borrows(account) {
			return false, nil
		}
		creds := ReadClaudeCodeCredentials(env)
		if creds == nil || anyString(creds["refreshToken"]) == "" {
			return false, nil
		}
		creds["expiresAt"] = float64(0)
		if _, err := refreshClaudeCodeOAuthToken(env, creds); err != nil {
			var failure *credentials.AuthError
			if errors.As(err, &failure) {
				failure.Message = "The Claude Code sign-in could not be renewed. Sign in to Claude Code again, or add an account of your own to " +
					account.Provider.Label() + " in /providers."
				return true, failure
			}
			return true, credentials.Failed(anthropicconfig.Name, "refresh_failed", "The Claude Code sign-in could not be renewed. Sign in to Claude Code again, "+
				"or add an account of your own to "+account.Provider.Label()+" in /providers.", false, err)
		}
		return true, nil
	}
	if refresh == "" {
		return false, nil
	}
	state, err := RefreshAnthropicOAuthPure(env, refresh, true)
	if err != nil {
		if IsTerminalAnthropicRefreshError(err) {
			return true, credentials.Failed(anthropicconfig.Name, "invalid_grant", "The Claude sign-in of this account no longer works, so it leaves "+
				"the rotation. "+credentials.Relogin(account.Provider.Label()), true, err)
		}
		return true, err
	}
	expires, _ := state["expires_at_ms"].(float64)
	return true, account.Rewrite(map[string]any{anthropicconfig.Token: state["access_token"], anthropicconfig.RefreshToken: state["refresh_token"],
		anthropicconfig.TokenExpires: int64(expires)})
}

// Error of a sign-in that ended without a token
var errNoToken = errors.New("The sign-in did not finish, so no account was added. Start the sign-in again.")
