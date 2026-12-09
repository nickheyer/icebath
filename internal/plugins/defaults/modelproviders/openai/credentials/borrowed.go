package credentials

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	openaimodels "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

const CodexCLI = "Codex CLI"

// Borrowed reuses the ChatGPT sign-in stored by Codex CLI.
var Borrowed = credentials.SignIn{Spec: openaiconfig.Name, Title: "Codex CLI sign-in on this computer", Type: "codex-cli", Run: borrow}

func borrow(*credentials.Prompter) (credentials.Signed, error) {
	return credentials.Signed{Fields: map[string]any{providerconfig.Program: CodexCLI}}, nil
}

type borrowed struct {
	mu sync.Mutex
}

// AuthPath returns the path to Codex CLI's auth.json file.
func AuthPath(getenv func(string) string) string {
	home := cmp.Or(strings.TrimSpace(getenv("CODEX_HOME")), filepath.Join("~", ".codex"))
	return filepath.Join(fsx.ExpandFrom(home, getenv), "auth.json")
}

func readAuth(path string) map[string]any {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var auth map[string]any
	if json.Unmarshal(data, &auth) != nil {
		return nil
	}
	return auth
}

func token(auth map[string]any, name string) string {
	tokens, _ := auth["tokens"].(map[string]any)
	value, _ := tokens[name].(string)
	return strings.TrimSpace(value)
}

// accountHeaders returns the account headers of the Codex CLI's sign-in: those its access token's claims state, with the account id its
// auth.json keeps winning over the claim, as the Codex CLI sends it
func accountHeaders(auth map[string]any, access string) map[string]string {
	headers := openaimodels.AccountHeaders(access)
	if id := token(auth, "account_id"); id != "" {
		headers[openaimodels.AccountHeader] = id
	}
	return headers
}

func uses(account credentials.Account) bool {
	return account.Spec() == openaiconfig.Name && account.Name != "" && account.Program() == CodexCLI
}

func (b *borrowed) Credential(account credentials.Account) (credentials.Credential, bool) {
	if !uses(account) || account.Ignores(CodexCLI) {
		return credentials.Credential{}, false
	}
	auth := readAuth(AuthPath(account.Fields.Getenv))
	access := token(auth, "access_token")
	if access == "" {
		return credentials.Credential{}, false
	}
	return credentials.Credential{APIKey: access, BaseURL: Inference(account), Auth: provider.AuthOAuth, Origin: credentials.External, Source: CodexCLI,
		Headers: accountHeaders(auth, access), Expires: credentials.JWTExpiry(access), Identity: cmp.Or(Identity(token(auth, "id_token")), Identity(access))}, true
}

func (b *borrowed) Why(account credentials.Account) (string, bool) {
	if !uses(account) {
		return "", false
	}
	path := AuthPath(account.Fields.Getenv)
	switch auth := readAuth(path); {
	case account.Ignores(CodexCLI):
		return "It uses the sign-in of Codex CLI, which " + account.Provider.Label() + " leaves out until you turn it on again.", true
	case auth == nil:
		return "It uses the sign-in of Codex CLI, and none was found in " + fsx.Tilde(path) + ". Sign in with `codex login`, then try again.", true
	case token(auth, "access_token") == "":
		return "Codex CLI signs in with an API key rather than a ChatGPT account. Sign in with `codex login`, then try again.", true
	}
	return "The sign-in of Codex CLI in " + fsx.Tilde(path) + " ran out and could not be renewed. Sign in again with `codex login`.", true
}

func (b *borrowed) Due(account credentials.Account) bool {
	if !uses(account) || account.Ignores(CodexCLI) {
		return false
	}
	auth := readAuth(AuthPath(account.Fields.Getenv))
	if token(auth, "refresh_token") == "" {
		return false
	}
	expires := credentials.JWTExpiry(token(auth, "access_token"))
	return !expires.IsZero() && time.Now().Add(skew).After(expires)
}

func (b *borrowed) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if !uses(account) || account.Ignores(CodexCLI) {
		return false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	path := AuthPath(account.Fields.Getenv)
	beforeAccess := token(readAuth(path), "access_token")
	lockPath := strings.TrimSuffix(path, filepath.Ext(path)) + ".lock"
	unlock, err := fsx.Lock(ctx, lockPath, max(timeout(account)+5*time.Second, 25*time.Second))
	if err != nil {
		return true, err
	}
	defer unlock()
	auth := readAuth(path)
	refresh := token(auth, "refresh_token")
	if refresh == "" {
		return false, nil
	}
	// If another process or Codex CLI already rotated the token on disk while we waited for the lock, adopt it instead of re-spending the refresh token.
	if currentAccess := token(auth, "access_token"); currentAccess != "" && beforeAccess != "" && currentAccess != beforeAccess {
		if expires := credentials.JWTExpiry(currentAccess); expires.IsZero() || time.Now().Add(skew).Before(expires) {
			return true, nil
		}
	}
	tokens, err := Refresh(ctx, account.Fields.Getenv, refresh, account.Provider.Label(), timeout(account))
	if err != nil {
		if again := readAuth(path); token(again, "refresh_token") != refresh && token(again, "access_token") != "" {
			return true, nil
		}
		if failure, ok := errors.AsType[*credentials.AuthError](err); ok && failure.Relogin {
			failure.Message = "The Codex CLI sign-in could not be renewed. Sign in with `codex login` again, or sign in to " +
				account.Provider.Label() + " with a ChatGPT account of icebath's own in /providers."
		}
		return true, err
	}
	again := readAuth(path)
	if again == nil {
		again = auth
	}
	inner, _ := again["tokens"].(map[string]any)
	if inner == nil {
		inner = map[string]any{}
	}
	inner["access_token"], inner["refresh_token"] = tokens.Access, tokens.Refresh
	if tokens.ID != "" {
		inner["id_token"] = tokens.ID
	}
	again["tokens"] = inner
	again["last_refresh"] = tokens.Refreshed
	data, err := json.MarshalIndent(again, "", "  ")
	if err != nil {
		return true, err
	}
	return true, fsx.Replace(path, append(data, '\n'), 0o600)
}
