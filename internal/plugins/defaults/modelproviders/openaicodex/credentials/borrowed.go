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
	openaicodexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaicodex/config"
	codexmodels "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openaicodex/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Program a borrowed sign-in comes from, as an account that uses it names it
const CodexCLI = "Codex CLI"

// The ChatGPT sign-in Codex CLI keeps on this computer, used as it is and renewed where Codex keeps it, so Codex and icebath share one
// sign-in rather than spending each other's
var Borrowed = credentials.SignIn{Spec: openaicodexconfig.Name, Title: "Codex CLI sign-in on this computer", Type: "codex-cli", Run: borrow}

// Account that uses the sign-in Codex CLI keeps. The sign-in is read by the server, on its computer and with the account's environment, so
// the server is the one that looks for it as it keeps the account, and refuses one it does not find
func borrow(*credentials.Prompter) (credentials.Signed, error) {
	return credentials.Signed{Fields: map[string]any{providerconfig.Program: CodexCLI}}, nil
}

// Sign-ins of Codex CLI that accounts use, renewed one at a time in this process
type borrowed struct {
	mu sync.Mutex
}

// Path of the file Codex CLI keeps its sign-in in: auth.json in the folder CODEX_HOME of the environment names, otherwise in .codex in the
// home folder
func AuthPath(getenv func(string) string) string {
	home := cmp.Or(strings.TrimSpace(getenv("CODEX_HOME")), filepath.Join("~", ".codex"))
	return filepath.Join(fsx.ExpandFrom(home, getenv), "auth.json")
}

// What Codex CLI keeps of its sign-in, nil when it keeps none there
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

// Reads one token of the sign-in Codex CLI keeps, by its name within tokens
func token(auth map[string]any, name string) string {
	tokens, _ := auth["tokens"].(map[string]any)
	value, _ := tokens[name].(string)
	return strings.TrimSpace(value)
}

// Whether the account uses the sign-in Codex CLI keeps
func uses(account credentials.Account) bool {
	return account.Spec() == openaicodexconfig.Name && account.Name != "" && account.Program() == CodexCLI
}

func (b *borrowed) Credential(account credentials.Account) (credentials.Credential, bool) {
	if !uses(account) || account.Ignores(CodexCLI) {
		return credentials.Credential{}, false
	}
	access := token(readAuth(AuthPath(account.Fields.Getenv)), "access_token")
	if access == "" {
		return credentials.Credential{}, false
	}
	return credentials.Credential{APIKey: access, Auth: provider.AuthOAuth, Origin: credentials.External, Source: CodexCLI,
		Headers: codexmodels.AccountHeaders(access), Expires: credentials.JWTExpiry(access), Identity: Identity(access)}, true
}

// Says what keeps an account that uses the sign-in of Codex CLI from having one: the provider leaving it out, no sign-in where Codex keeps
// it, or one that ran out and could not be renewed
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

// Whether the sign-in of Codex CLI the account uses runs out within the margin and keeps the refresh token that renews it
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

// Renews the sign-in of Codex CLI the account uses and writes it back where Codex keeps it, every other field of the file as it was. A
// sign-in Codex renewed meanwhile is taken as it is, so the two never spend one refresh token twice
func (b *borrowed) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if !uses(account) || account.Ignores(CodexCLI) {
		return false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	path := AuthPath(account.Fields.Getenv)
	auth := readAuth(path)
	refresh := token(auth, "refresh_token")
	if refresh == "" {
		return false, nil
	}
	if expires := credentials.JWTExpiry(token(auth, "access_token")); !expires.IsZero() && time.Now().Add(skew).Before(expires) {
		return true, nil
	}
	tokens, err := Refresh(ctx, account.Fields.Getenv, refresh, account.Provider.Label(), timeout(account))
	if err != nil {
		if again := readAuth(path); token(again, "refresh_token") != refresh && token(again, "access_token") != "" {
			// Codex renewed it while this renewal waited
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
