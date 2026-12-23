package credentials

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	githubcopilotconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// ClientID is the VS Code Copilot GitHub App client ID used to exchange ghu_ tokens.
	ClientID = "Iv1.b507a08c87ecfe98"
	// exchangeURL is the GitHub endpoint that exchanges a GitHub token for a Copilot API token.
	exchangeURL = "https://api.github.com/copilot_internal/v2/token"
	// Client identity headers sent to the token exchange and Copilot API.
	EditorVersion    = "vscode/1.104.1"
	exchangeAgent    = "GitHubCopilotChat/0.26.7"
	RequestUserAgent = "IcebathAgent/1.0"
	// Renew exchanged tokens this long before expiry.
	margin = 2 * time.Minute
	// Retry count and linear backoff step for token exchange requests.
	attempts = 3
	backoff  = 1500 * time.Millisecond
	// Cooldown durations after a transient exchange failure or a permanent rejection.
	transientMemo = time.Minute
	permanentMemo = 30 * time.Minute
)

// Supported GitHub token prefixes for the Copilot API.
var prefixes = []string{"gho_", "github_pat_", "ghu_"}

// Environment variables checked for a GitHub token, in priority order.
var variables = []string{githubcopilotconfig.CopilotTokenEnv, githubcopilotconfig.GHTokenEnv, githubcopilotconfig.GitHubTokenEnv}

// Error substrings indicating the exchanged Copilot token is stale or degraded for the requested model.
var staleMarkers = []string{"model_not_available_for_integrator", "not available for integrator", "model_not_supported", "the requested model is not supported"}

// Matches the proxy-ep field in an exchanged token to extract the account API host, compiled on first use.
var proxyEndpoint = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?:^|;)\s*proxy-ep=([^;\s]+)`) })

// Exchanged Copilot API token, its expiration timestamp, and the account API base URL.
type exchanged struct {
	Token   string  `json:"api_token"`
	Expires float64 `json:"expires_at"`
	BaseURL string  `json:"base_url,omitempty"`
}

func (e exchanged) fresh() bool {
	return e.Token != "" && time.Now().Add(margin).Before(time.Unix(int64(e.Expires), 0))
}

func (e exchanged) valid() bool {
	return e.Token != "" && time.Now().Before(time.Unix(int64(e.Expires), 0))
}

// source caches Copilot API tokens exchanged from account or env GitHub tokens in memory and per-profile disk cache.
// Maps are keyed by profile and token fingerprint so separate profiles never share exchanged tokens.
type source struct {
	config   *config.Config
	mu       sync.Mutex
	tokens   map[string]exchanged
	failures map[string]time.Time
	lastErr  map[string]string
	// Serializes concurrent exchange requests per token key.
	locks map[string]*sync.Mutex
	// Tracks token keys that have already logged an exchange warning.
	warned map[string]bool
	// Cached token expiration timestamps per profile cache file, indexed by token hash, reloaded only when the file changes.
	expiries credentials.Files[map[string]float64]
}

func Register(registry *credentials.Registry, cfg *config.Config) {
	// The Copilot editor plugins keep their GitHub sign-in in these home folders.
	cfg.Register(config.Credentials{Files: []config.CredentialFile{{Path: tokenCache}},
		Home: []string{".config/github-copilot", "AppData/Local/github-copilot"}})
	registry.Register(&source{config: cfg, tokens: map[string]exchanged{}, failures: map[string]time.Time{}, lastErr: map[string]string{},
		locks: map[string]*sync.Mutex{}, warned: map[string]bool{}})
	registry.Register(acp{})
}

// id returns the cache key combining the profile name and GitHub token fingerprint.
func (s *source) id(account credentials.Account, githubToken string) string {
	return account.Fields.Profile() + "/" + fingerprint(githubToken)
}

// tokenCache is the profile file, relative to the profile folder, caching exchanged Copilot tokens.
const tokenCache = "cache/copilot_jwt.json"

// file returns the per-profile cache file path for exchanged Copilot tokens, or "" when unbound.
func (s *source) file(profile string) string {
	if s.config == nil || profile == "" {
		return ""
	}
	return filepath.Join(s.config.ProfileDir(profile), filepath.FromSlash(tokenCache))
}

// acp locates the local Copilot CLI binary for Copilot CLI program accounts.
type acp struct{}

func (acp) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != githubcopilotconfig.CopilotName || account.Program() != githubcopilotconfig.Program {
		return credentials.Credential{}, false
	}
	if account.Ignores(githubcopilotconfig.Program) {
		return credentials.Credential{}, false
	}
	command, _, err := account.Provider.Launch(account.Provider.Settings.LookupEnv)
	if err != nil || command == "" {
		return credentials.Credential{}, false
	}
	found, ok := provider.Locate(command, account.Provider.Settings.LookupEnv)
	if !ok {
		return credentials.Credential{}, false
	}
	return credentials.Credential{
		BaseURL: githubcopilotconfig.ACPBaseURL,
		Auth:    provider.AuthOAuth,
		Origin:  credentials.External,
		Source:  found,
		Program: true,
	}, true
}

func (acp) Why(account credentials.Account) (string, bool) {
	if account.Spec() != githubcopilotconfig.CopilotName || account.Program() != githubcopilotconfig.Program {
		return "", false
	}
	if account.Ignores(githubcopilotconfig.Program) {
		return "Copilot CLI is turned off for this account.", true
	}
	command, _, err := account.Provider.Launch(account.Provider.Settings.LookupEnv)
	switch {
	case err != nil:
		return err.Error(), true
	case command == "":
		return "No Copilot CLI command is configured. Set CLI command in /providers.", true
	}
	if _, ok := provider.Locate(command, account.Provider.Settings.LookupEnv); ok {
		return "", false
	}
	return "Executable " + command + " was not found. Install it with npm install -g @github/copilot, or set COPILOT_CLI_PATH to its path.", true
}

// Supported reports whether the Copilot API accepts token, returning a reason if not.
func Supported(token string) (bool, string) {
	token = strings.TrimSpace(token)
	switch {
	case token == "":
		return false, "Token is empty."
	case strings.HasPrefix(token, "ghp_"):
		return false, "Copilot does not accept classic personal access tokens (ghp_). Sign in via /providers, " +
			"or use a fine-grained token (github_pat_) with Copilot Requests permission."
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(token, prefix) {
			return true, "OK"
		}
	}
	return false, "Unsupported GitHub token prefix. Use a token starting with " + strings.Join(prefixes, ", ") + "."
}

// Tracks unsupported env-var tokens already logged so each (variable, token) pair warns only once. The map is made on the first warning.
var told struct {
	sync.Mutex
	by map[string]bool
}

// Maximum tracked unsupported tokens before resetting the warning cache.
const toldLimit = 64

// tell logs one warning per (variable, token) pair when a token is unsupported.
func tell(variable, token, why string) {
	key := variable + "\x00" + fingerprint(token)
	told.Lock()
	seen := told.by[key]
	if !seen {
		if told.by == nil {
			told.by = map[string]bool{}
		}
		if len(told.by) >= toldLimit {
			clear(told.by)
		}
		told.by[key] = true
	}
	told.Unlock()
	if !seen {
		log.Warn().Str("variable", variable).Str("why", why).Msg("Unsupported GitHub token for Copilot")
	}
}

// raw returns the account API key or the first supported GitHub token from environment variables, along with the variable name if from env.
func raw(account credentials.Account) (credentials.Credential, string, bool) {
	if found, ok := account.Lookup(providerconfig.APIKeyField); ok {
		if supported, _ := Supported(found.APIKey); supported {
			return found, "", true
		}
	}
	configured := account.Name != "" || account.Provider.Settings.Prefix() != ""
	vars := variables
	if !configured {
		vars = []string{githubcopilotconfig.CopilotTokenEnv}
	}
	for _, variable := range vars {
		found, ok := account.Lookup("", variable)
		if !ok {
			continue
		}
		if supported, why := Supported(found.APIKey); supported {
			return found, variable, true
		} else if configured {
			tell(variable, found.APIKey, why)
		}
	}
	return credentials.Credential{}, "", false
}

// fromCopilotVariable reports whether account resolves its token from the Copilot-specific environment variable.
func fromCopilotVariable(account credentials.Account) bool {
	_, variable, ok := raw(account)
	return ok && variable == githubcopilotconfig.CopilotTokenEnv
}

// chosen reports whether the profile explicitly configured Copilot, allowing token exchange.
func chosen(account credentials.Account) bool {
	return account.Name != "" || account.Provider.Settings.Prefix() != "" || fromCopilotVariable(account)
}

func fingerprint(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:8])
}

// Headers returns the standard HTTP headers required for Copilot API requests.
func Headers() map[string]string {
	return map[string]string{"Editor-Version": EditorVersion, "User-Agent": RequestUserAgent, "Copilot-Integration-Id": "vscode-chat",
		"Openai-Intent": "conversation-edits", "x-initiator": "agent"}
}

// authKind returns AuthOAuth for GitHub OAuth tokens (gho_/ghu_) and AuthAPIKey for fine-grained PATs.
func authKind(token string) provider.AuthKind {
	trimmed := strings.TrimSpace(token)
	if strings.HasPrefix(trimmed, "gho_") || strings.HasPrefix(trimmed, "ghu_") {
		return provider.AuthOAuth
	}
	return provider.AuthAPIKey
}

// Credential returns the exchanged Copilot API token when valid, never falling back to raw ghu_/gho_ OAuth tokens after an exchange failure.
func (s *source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != githubcopilotconfig.CopilotName || account.Program() != "" {
		return credentials.Credential{}, false
	}
	found, _, ok := raw(account)
	if !ok {
		return credentials.Credential{}, false
	}
	rawToken := found.APIKey
	found.Auth, found.Headers = authKind(rawToken), Headers()
	// Environment-variable tokens have no sign-in user identity, so fall back to the token fingerprint.
	if found.Identity == "" && account.Name == "" {
		found.Identity = credentials.Fingerprint(rawToken)
	}
	key := s.id(account, rawToken)
	if token, ok := s.cached(key); ok {
		found.APIKey, found.BaseURL, found.Expires = token.Token, token.BaseURL, time.Unix(int64(token.Expires), 0)
		return found, true
	}
	if token, ok := s.usableCached(key); ok {
		found.APIKey, found.BaseURL, found.Expires = token.Token, token.BaseURL, time.Unix(int64(token.Expires), 0)
		return found, true
	}
	if found.Auth == provider.AuthOAuth {
		if _, failed := s.failed(key); failed {
			return credentials.Credential{}, false
		}
		found.APIKey = ""
		found.Expires = time.Unix(1, 0)
		found.Token = func(ctx context.Context) (string, error) {
			if _, err := s.Renew(ctx, account); err != nil {
				if token, ok := s.usableCached(key); ok {
					return token.Token, nil
				}
				return "", err
			}
			if token, ok := s.usableCached(key); ok {
				return token.Token, nil
			}
			return "", errors.New("GitHub Copilot token exchange did not produce a usable API token.")
		}
	}
	return found, true
}

// usableCached returns a still-unexpired exchanged token even if it is within the renewal margin.
func (s *source) usableCached(id string) (exchanged, bool) {
	s.mu.Lock()
	token, ok := s.tokens[id]
	s.mu.Unlock()
	if ok && token.valid() {
		return token, true
	}
	profile, hash, _ := strings.Cut(id, "/")
	if token, ok := s.load(profile)[hash]; ok && token.valid() {
		s.mu.Lock()
		s.tokens[id] = token
		s.mu.Unlock()
		return token, true
	}
	return exchanged{}, false
}

func (s *source) failed(id string) (string, bool) {
	s.mu.Lock()
	until := s.failures[id]
	msg := s.lastErr[id]
	s.mu.Unlock()
	if time.Now().Before(until) {
		return cmp.Or(msg, "GitHub rejected Copilot token exchange."), true
	}
	return "", false
}

func (s *source) Why(account credentials.Account) (string, bool) {
	if account.Spec() != githubcopilotconfig.CopilotName || account.Program() != "" || !chosen(account) {
		return "", false
	}
	found, _, ok := raw(account)
	if !ok {
		return "", false
	}
	if reason, failed := s.failed(s.id(account, found.APIKey)); failed {
		return reason, true
	}
	return "", false
}

// cached returns a fresh exchanged token from memory or the profile cache.
func (s *source) cached(id string) (exchanged, bool) {
	s.mu.Lock()
	token, ok := s.tokens[id]
	s.mu.Unlock()
	if ok && token.fresh() {
		return token, true
	}
	profile, hash, _ := strings.Cut(id, "/")
	file := s.file(profile)
	if file == "" {
		return exchanged{}, false
	}
	expiries := s.expiries.Read(file, func() map[string]float64 {
		out := map[string]float64{}
		for kept, token := range s.load(profile) {
			if token.Token != "" {
				out[kept] = token.Expires
			}
		}
		return out
	})
	if expires, ok := expiries[hash]; !ok || !time.Now().Add(margin).Before(time.Unix(int64(expires), 0)) {
		return exchanged{}, false
	}
	if token, ok := s.load(profile)[hash]; ok && token.fresh() {
		s.mu.Lock()
		s.tokens[id] = token
		s.mu.Unlock()
		return token, true
	}
	return exchanged{}, false
}

// load reads cached exchanged tokens for profile, keyed by GitHub token hash.
func (s *source) load(profile string) map[string]exchanged {
	stored := map[string]exchanged{}
	file := s.file(profile)
	if file == "" {
		return stored
	}
	raw, err := os.ReadFile(file)
	if err != nil || len(raw) > 1<<20 {
		return stored
	}
	json.Unmarshal(raw, &stored)
	return stored
}

// save writes or removes the exchanged token in the profile cache under a file lock and prunes expired entries.
func (s *source) save(id string, token exchanged) {
	profile, hash, _ := strings.Cut(id, "/")
	file := s.file(profile)
	if file == "" {
		return
	}
	release, err := fsx.Lock(context.Background(), file+".lock", 5*time.Second)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to save exchanged Copilot token")
		return
	}
	defer release()
	stored := s.load(profile)
	for k, kept := range stored {
		if time.Now().After(time.Unix(int64(kept.Expires), 0)) {
			delete(stored, k)
		}
	}
	if token.Token == "" {
		delete(stored, hash)
	} else {
		stored[hash] = token
	}
	encoded, err := json.Marshal(stored)
	if err == nil {
		err = fsx.Write(file, encoded, 0o600)
	}
	s.expiries.Forget(file)
	if err != nil {
		log.Debug().Err(err).Msg("Failed to save exchanged Copilot token")
	}
}

// Due reports whether the account needs a token exchange and is not in a failure cooldown.
func (s *source) Due(account credentials.Account) bool {
	if account.Spec() != githubcopilotconfig.CopilotName || account.Program() != "" || !chosen(account) {
		return false
	}
	found, _, ok := raw(account)
	if !ok {
		return false
	}
	key := s.id(account, found.APIKey)
	if _, fresh := s.cached(key); fresh {
		return false
	}
	if _, failed := s.failed(key); failed {
		return false
	}
	return true
}

// Renew exchanges the account's GitHub token for a Copilot API token. A token that is close to its expiry stays in use when the
// exchange fails. A fresh token is only renewed because the provider turned it down, so it is dropped before the exchange and the
// renewal never answers with it again.
func (s *source) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if account.Spec() != githubcopilotconfig.CopilotName || account.Program() != "" || !chosen(account) {
		return false, nil
	}
	found, _, ok := raw(account)
	if !ok {
		return false, nil
	}
	rawToken := found.APIKey
	isOAuth := authKind(rawToken) == provider.AuthOAuth
	key := s.id(account, rawToken)
	// The fresh token the caller was handed, if any. A renewal asked for while one exists means the provider turned that token down.
	seen, _ := s.cached(key)
	s.mu.Lock()
	lock, ok := s.locks[key]
	if !ok {
		lock = &sync.Mutex{}
		s.locks[key] = lock
	}
	s.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	// A different fresh token is the renewal: another caller exchanged while this one waited for the lock, or another process did
	// and left its token in the profile cache.
	if now, fresh := s.cached(key); fresh && now.Token != seen.Token {
		return true, nil
	}
	profile, hash, _ := strings.Cut(key, "/")
	if kept, ok := s.load(profile)[hash]; ok && kept.fresh() && kept.Token != seen.Token {
		s.mu.Lock()
		s.tokens[key] = kept
		s.mu.Unlock()
		return true, nil
	}
	s.mu.Lock()
	delete(s.failures, key)
	delete(s.lastErr, key)
	if seen.Token != "" {
		delete(s.tokens, key)
	}
	s.mu.Unlock()
	// Clears the rejected token on disk so it is never reused even if the refresh exchange below fails.
	if seen.Token != "" {
		s.save(key, exchanged{})
	}
	token, permanent, err := s.exchange(ctx, account.Fields.Getenv, rawToken, key)
	if err != nil {
		if ctx.Err() != nil && !permanent {
			return true, err
		}
		s.mu.Lock()
		s.lastErr[key] = err.Error()
		if !time.Now().Before(s.failures[key]) {
			s.failures[key] = time.Now().Add(transientMemo)
		}
		if permanent {
			delete(s.tokens, key)
		}
		first := !s.warned[key]
		s.warned[key] = true
		s.mu.Unlock()
		if permanent {
			s.save(key, exchanged{})
		}
		if first {
			if isOAuth {
				log.Warn().Err(err).Msg("Copilot token exchange failed, and raw GitHub OAuth tokens are not sent directly for inference")
			} else {
				log.Warn().Err(err).Msg("Copilot token exchange failed, falling back to the fine-grained GitHub token")
			}
		}
		return true, err
	}
	s.mu.Lock()
	s.tokens[key] = token
	delete(s.failures, key)
	delete(s.lastErr, key)
	delete(s.warned, key)
	s.mu.Unlock()
	s.save(key, token)
	return true, nil
}

// Stale reports whether a 400 API error indicates the exchanged token is stale for the requested model.
func (s *source) Stale(account credentials.Account, failure *provider.APIError) bool {
	if account.Spec() != githubcopilotconfig.CopilotName || account.Program() != "" {
		return false
	}
	text := strings.ToLower(failure.Message)
	if failure.StatusCode != 400 && !strings.Contains(text, "error code: 400") {
		return false
	}
	for _, marker := range staleMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// exchange trades a GitHub token for a Copilot token, retrying transient failures up to three times with cooldowns.
func (s *source) exchange(ctx context.Context, env httpx.Env, githubToken, key string) (exchanged, bool, error) {
	s.mu.Lock()
	until := s.failures[key]
	s.mu.Unlock()
	if left := time.Until(until); left > 0 {
		return exchanged{}, false, fmt.Errorf("GitHub rejected Copilot access recently. Wait %s before retrying.", strs.About(left))
	}
	var last error
	var lastStatus int
	permanent := false
	for attempt := 1; attempt <= attempts; attempt++ {
		token, status, err := once(ctx, env, githubToken)
		if err == nil {
			return token, false, nil
		}
		last, lastStatus = err, status
		if permanent = status == 401 || status == 403 || status == 404; permanent {
			break
		}
		if attempt < attempts {
			if err := credentials.Sleep(ctx, time.Duration(attempt)*backoff); err != nil {
				return exchanged{}, false, err
			}
		}
	}
	if ctx.Err() != nil && !permanent {
		return exchanged{}, false, ctx.Err()
	}
	memo := transientMemo
	if permanent {
		memo = permanentMemo
	}
	s.mu.Lock()
	s.failures[key] = time.Now().Add(memo)
	s.mu.Unlock()
	if permanent {
		return exchanged{}, true, credentials.Failed(githubcopilotconfig.CopilotName, "copilot_exchange_denied",
			fmt.Sprintf("GitHub rejected Copilot token exchange: %v. Sign in to GitHub Copilot again in /providers.", last), lastStatus == 401, last)
	}
	return exchanged{}, false, fmt.Errorf("Copilot token exchange failed after %d attempts: %w", attempts, last)
}

func once(ctx context.Context, env httpx.Env, githubToken string) (exchanged, int, error) {
	capped, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	reply, err := credentials.Get(capped, credentials.Client(env, 15*time.Second), exchangeURL, map[string]string{"Authorization": "token " + githubToken,
		"User-Agent": exchangeAgent, "Accept": "application/json", "Editor-Version": EditorVersion})
	if err != nil {
		return exchanged{}, 0, err
	}
	if reply.Status < 200 || reply.Status >= 300 {
		return exchanged{}, reply.Status, fmt.Errorf("GitHub token exchange returned HTTP %d", reply.Status)
	}
	payload, err := reply.JSON()
	if err != nil {
		return exchanged{}, reply.Status, err
	}
	token := exchanged{Token: credentials.Text(payload["token"])}
	if token.Token == "" {
		return exchanged{}, reply.Status, errors.New("GitHub token exchange response omitted the API token")
	}
	if expires, ok := payload["expires_at"].(float64); ok && expires > 0 {
		token.Expires = expires
	} else {
		token.Expires = float64(time.Now().Add(30 * time.Minute).Unix())
	}
	if endpoints, ok := payload["endpoints"].(map[string]any); ok {
		token.BaseURL = strings.TrimRight(credentials.Text(endpoints["api"]), "/")
	}
	if token.BaseURL == "" {
		token.BaseURL = account(token.Token)
	}
	return token, reply.Status, nil
}

// account extracts the Copilot API base URL from the token's proxy-ep field, replacing a proxy. prefix with api.
func account(token string) string {
	match := proxyEndpoint().FindStringSubmatch(token)
	if match == nil {
		return ""
	}
	host := strings.TrimRight(strings.TrimPrefix(strings.TrimPrefix(match[1], "https://"), "http://"), "/")
	if rest, ok := strings.CutPrefix(host, "proxy."); ok {
		host = "api." + rest
	}
	return "https://" + host
}

// SignIn runs the GitHub device-code OAuth flow for Copilot and validates the resulting token.
var SignIn = credentials.SignIn{
	Spec:  githubcopilotconfig.CopilotName,
	Title: "GitHub sign-in",
	About: "Sign in with your GitHub account in the browser",
	Type:  credentials.OAuth,
	Run:   signIn,
}

// Program connects the Copilot CLI of the computer icebath runs on over the Agent Client Protocol, which runs it for each request.
var Program = credentials.SignIn{
	Spec:  githubcopilotconfig.CopilotName,
	Title: githubcopilotconfig.Program,
	About: "Run the Copilot CLI on the icebath computer over ACP",
	Type:  githubcopilotconfig.ProgramType,
	Local: true,
	Run:   program,
}

// programVariables name the command the provider runs the Copilot CLI with, before its command setting and the copilot program.
var programVariables = []string{"ICEBATH_COPILOT_ACP_COMMAND", "COPILOT_CLI_PATH"}

// program saves an account that runs the Copilot CLI of the computer icebath runs on, and says so when that computer does not have the
// command the provider runs: the CLI may sit on a PATH of the profile apart from the server's own, so its absence here is told, not
// refused.
func program(p *credentials.Prompter) (credentials.Signed, error) {
	command := ""
	for _, name := range programVariables {
		if p.Env != nil {
			if command = strings.TrimSpace(p.Env(name)); command != "" {
				break
			}
		}
	}
	command = fsx.ExpandHome(cmp.Or(command, strings.TrimSpace(p.Settings[providerconfig.Command]), "copilot"))
	if _, err := exec.LookPath(command); err != nil {
		p.Say("The computer icebath runs on has no %s program on its PATH. Install the Copilot CLI there with npm install -g "+
			"@github/copilot and sign in to it with copilot login before this account sends a request.", command)
	}
	return credentials.Signed{Fields: map[string]any{providerconfig.Program: githubcopilotconfig.Program}}, nil
}

func signIn(p *credentials.Prompter) (credentials.Signed, error) {
	client := credentials.Client(p.Env, 15*time.Second)
	header := map[string]string{"Accept": "application/json", "User-Agent": RequestUserAgent}
	reply, err := credentials.PostForm(p.Ctx, client, "https://github.com/login/device/code", url.Values{"client_id": {ClientID}, "scope": {"read:user"}}, header)
	if err != nil {
		return credentials.Signed{}, err
	}
	device, err := reply.JSON()
	if err != nil || reply.Status != 200 {
		return credentials.Signed{}, fmt.Errorf("GitHub failed to issue a device sign-in code (HTTP %d). Try again later.", reply.Status)
	}
	code, user := credentials.Text(device["device_code"]), credentials.Text(device["user_code"])
	if code == "" || user == "" {
		return credentials.Signed{}, errors.New("GitHub did not return a device sign-in code. Try again later.")
	}
	interval, ok := config.Whole(device["interval"])
	if !ok || interval < 1 {
		interval = 5
	}
	expires, ok := config.Whole(device["expires_in"])
	if !ok || expires <= 0 {
		expires = 900
	}
	link := credentials.Text(device["verification_uri"])
	if link == "" {
		link = "https://github.com/login/device"
	}
	p.Instructions(link, user)
	p.Say("Waiting for you to approve the sign-in.")
	payload, err := credentials.Poll{
		Provider: githubcopilotconfig.CopilotName,
		Post: func() (*credentials.Reply, error) {
			return credentials.PostForm(p.Ctx, credentials.Client(p.Env, 10*time.Second), "https://github.com/login/oauth/access_token",
				url.Values{"client_id": {ClientID}, "device_code": {code}, "grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}}, header)
		},
		Expires: time.Duration(expires) * time.Second,
		// Poll slightly slower than GitHub's advertised interval to avoid slow_down errors.
		Interval: time.Duration(interval+3) * time.Second,
	}.Run(p.Ctx)
	if err != nil {
		return credentials.Signed{}, err
	}
	token := credentials.Text(payload["access_token"])
	if supported, why := Supported(token); !supported {
		return credentials.Signed{}, credentials.Failed(githubcopilotconfig.CopilotName, "copilot_token_unsupported", why, false, nil)
	}
	identity := githubIdentity(p.Ctx, p.Env, token)
	return credentials.Signed{Fields: map[string]any{providerconfig.APIKeyField: token}, Identity: identity}, nil
}

// githubIdentity fetches the signed-in GitHub username from /user on a best-effort basis.
func githubIdentity(ctx context.Context, env httpx.Env, token string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	capped, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	reply, err := credentials.Get(capped, credentials.Client(env, 10*time.Second), "https://api.github.com/user", map[string]string{
		"Authorization": "Bearer " + token,
		"Accept":        "application/vnd.github+json",
		"User-Agent":    RequestUserAgent,
	})
	if err != nil || reply.Status < 200 || reply.Status >= 300 {
		return ""
	}
	user, err := reply.JSON()
	if err != nil {
		return ""
	}
	return cmp.Or(credentials.Text(user["login"]), credentials.Text(user["email"]))
}

// SignIns returns the sign-in flows for GitHub Copilot accounts.
func (*source) SignIns() []credentials.SignIn {
	way := SignIn
	way.Attended = true
	way.Shared = map[string]string{githubcopilotconfig.GitHubTokenEnv: "also used by git", githubcopilotconfig.GHTokenEnv: "also used by git"}
	return []credentials.SignIn{way, Program}
}
