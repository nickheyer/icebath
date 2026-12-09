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
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	githubcopilotconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/githubcopilot/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// GitHub App of VS Code's Copilot, whose ghu_ tokens the Copilot API exchanges
	ClientID = "Iv1.b507a08c87ecfe98"
	// Where a GitHub token is exchanged for a Copilot API token
	exchangeURL = "https://api.github.com/copilot_internal/v2/token"
	// What the exchange and the Copilot API are told the client is
	EditorVersion    = "vscode/1.104.1"
	exchangeAgent    = "GitHubCopilotChat/0.26.7"
	RequestUserAgent = "IcebathAgent/1.0"
	// An exchanged token is renewed this long before it expires
	margin = 2 * time.Minute
	// Tries of one exchange, the wait growing by this between them
	attempts = 3
	backoff  = 1500 * time.Millisecond
	// How long a failed exchange isn't tried again: one that may pass, and one GitHub refused
	transientMemo = time.Minute
	permanentMemo = 30 * time.Minute
)

// Prefixes of the GitHub tokens the Copilot API takes
var prefixes = []string{"gho_", "github_pat_", "ghu_"}

// Variables a GitHub token is read from, in order
var variables = []string{githubcopilotconfig.CopilotTokenEnv, githubcopilotconfig.GHTokenEnv, githubcopilotconfig.GitHubTokenEnv}

// Refusals of a model that mean the exchanged token went stale or degraded
var staleMarkers = []string{"model_not_available_for_integrator", "not available for integrator", "model_not_supported", "the requested model is not supported"}

// proxy-ep field of an exchanged token naming the account's API host
var proxyEndpoint = regexp.MustCompile(`(?:^|;)\s*proxy-ep=([^;\s]+)`)

// Copilot API token one GitHub token was exchanged for, its expiry and the account's API address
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

// GitHub tokens of accounts and variables, each exchanged for a Copilot API token kept in memory and in the cache of its profile until it
// nears expiry. Every map is by the name id gives, so two profiles holding the same GitHub token never share an exchange
type source struct {
	config   *config.Config
	mu       sync.Mutex
	tokens   map[string]exchanged
	failures map[string]time.Time
	lastErr  map[string]string
	// One exchange at a time for each GitHub token
	locks map[string]*sync.Mutex
	// Tokens whose exchange already warned
	warned map[string]bool
	// When each exchange the cache of a profile keeps expires, by the hash of its GitHub token, read again once the file changes, so a
	// token with no fresh exchange there is told without reading the file
	expiries credentials.Files[map[string]float64]
}

func Register(registry *credentials.Registry, cfg *config.Config) {
	registry.Register(&source{config: cfg, tokens: map[string]exchanged{}, failures: map[string]time.Time{}, lastErr: map[string]string{},
		locks: map[string]*sync.Mutex{}, warned: map[string]bool{}})
	registry.Register(acp{})
}

// Name the exchange of the account's GitHub token is kept by: the account's profile, then a hash of the token
func (s *source) id(account credentials.Account, githubToken string) string {
	return account.Fields.Profile() + "/" + fingerprint(githubToken)
}

// File of the profile its exchanged tokens are kept in across runs, by a hash of the GitHub token each was exchanged for
func (s *source) file(profile string) string {
	return filepath.Join(s.config.ProfileDir(profile), "cache", "copilot_jwt.json")
}

// Evidence that the Copilot CLI behind copilot-acp can sign in: a GitHub token it takes in its variables, its own files never read
type acp struct{}

func (acp) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != githubcopilotconfig.ACPName {
		return credentials.Credential{}, false
	}
	for _, variable := range variables {
		if found, ok := account.Lookup("", variable); ok {
			if supported, _ := Supported(found.APIKey); supported {
				found.Auth = provider.AuthOAuth
				return found, true
			}
		}
	}
	return credentials.Credential{}, false
}

// Whether the Copilot API takes the token, and why not when it doesn't
func Supported(token string) (bool, string) {
	token = strings.TrimSpace(token)
	switch {
	case token == "":
		return false, "The token is empty."
	case strings.HasPrefix(token, "ghp_"):
		return false, "Copilot does not take classic personal access tokens, which start with ghp_. Sign in to Copilot in /providers, " +
			"or use a fine-grained token, starting with github_pat_, that has the Copilot Requests permission."
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(token, prefix) {
			return true, "OK"
		}
	}
	return false, "Copilot does not accept this kind of GitHub token. Use a token that starts with " + strings.Join(prefixes, ", ") + "."
}

// Variables whose token was told to be one the Copilot API does not take, by the variable and a hash of the token, so it is told once
var told = struct {
	sync.Mutex
	by map[string]bool
}{by: map[string]bool{}}

// Most tokens told of before the record starts over
const toldLimit = 64

// Tells once for each variable and token that the token is not one the Copilot API takes
func tell(variable, token, why string) {
	key := variable + "\x00" + fingerprint(token)
	told.Lock()
	seen := told.by[key]
	if !seen {
		if len(told.by) >= toldLimit {
			clear(told.by)
		}
		told.by[key] = true
	}
	told.Unlock()
	if !seen {
		log.Warn().Str("variable", variable).Str("why", why).Msg("A GitHub token is not one the Copilot API takes")
	}
}

// GitHub token of the account, otherwise of the first variable holding one the Copilot API takes
func raw(account credentials.Account) (credentials.Credential, bool) {
	if found, ok := account.Lookup(providerconfig.APIKeyField); ok {
		if supported, _ := Supported(found.APIKey); supported {
			return found, true
		}
	}
	for _, variable := range variables {
		found, ok := account.Lookup("", variable)
		if !ok {
			continue
		}
		if supported, why := Supported(found.APIKey); supported {
			return found, true
		} else {
			tell(variable, found.APIKey, why)
		}
	}
	return credentials.Credential{}, false
}

// Whether the profile chose Copilot, so its GitHub token may be sent to GitHub's exchange. A kind looked for without a provider isn't
func chosen(account credentials.Account) bool {
	return account.Provider.Settings.Prefix() != ""
}

func fingerprint(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:8])
}

// Headers every request to the Copilot API carries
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

// Copilot API token of the account's GitHub token while an exchange of it is valid; never falls back to sending raw ghu_/gho_ OAuth tokens after exchange failure.
func (s *source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != githubcopilotconfig.CopilotName {
		return credentials.Credential{}, false
	}
	found, ok := raw(account)
	if !ok {
		return credentials.Credential{}, false
	}
	rawToken := found.APIKey
	found.Auth, found.Headers = authKind(rawToken), Headers()
	// A token of a variable had no sign-in that named its GitHub user, so the token is its own principal
	if found.Identity == "" && account.Name == "" {
		found.Identity = credentials.Fingerprint(rawToken)
	}
	if !chosen(account) {
		return found, true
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
		return cmp.Or(msg, "GitHub refused Copilot token exchange."), true
	}
	return "", false
}

func (s *source) Why(account credentials.Account) (string, bool) {
	if account.Spec() != githubcopilotconfig.CopilotName || !chosen(account) {
		return "", false
	}
	found, ok := raw(account)
	if !ok {
		return "", false
	}
	if reason, failed := s.failed(s.id(account, found.APIKey)); failed {
		return reason, true
	}
	return "", false
}

// Exchange of the GitHub token of the name kept in memory, otherwise in the cache of its profile, while fresh
func (s *source) cached(id string) (exchanged, bool) {
	s.mu.Lock()
	token, ok := s.tokens[id]
	s.mu.Unlock()
	if ok && token.fresh() {
		return token, true
	}
	profile, hash, _ := strings.Cut(id, "/")
	expiries := s.expiries.Read(s.file(profile), func() map[string]float64 {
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

// Exchanges the cache of the profile keeps, by the hash of each GitHub token
func (s *source) load(profile string) map[string]exchanged {
	stored := map[string]exchanged{}
	raw, err := os.ReadFile(s.file(profile))
	if err != nil || len(raw) > 1<<20 {
		return stored
	}
	json.Unmarshal(raw, &stored)
	return stored
}

// Keeps the exchange of the name in the cache of its profile, dropping the expired ones, or forgets it for no token. Under a lock beside
// the file, so two processes keeping theirs at once never lose one
func (s *source) save(id string, token exchanged) {
	profile, hash, _ := strings.Cut(id, "/")
	file := s.file(profile)
	release, err := fsx.Lock(context.Background(), file+".lock", 5*time.Second)
	if err != nil {
		log.Debug().Err(err).Msg("The exchanged Copilot token could not be kept")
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
		log.Debug().Err(err).Msg("The exchanged Copilot token could not be kept")
	}
}

// Whether the account's GitHub token has no fresh exchange yet and is not waiting out a recent exchange failure
func (s *source) Due(account credentials.Account) bool {
	if account.Spec() != githubcopilotconfig.CopilotName || !chosen(account) {
		return false
	}
	found, ok := raw(account)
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

// Exchanges the account's GitHub token for a Copilot API token, keeping any valid cached token intact until the new exchange succeeds
func (s *source) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if account.Spec() != githubcopilotconfig.CopilotName || !chosen(account) {
		return false, nil
	}
	found, ok := raw(account)
	if !ok {
		return false, nil
	}
	rawToken := found.APIKey
	isOAuth := authKind(rawToken) == provider.AuthOAuth
	key := s.id(account, rawToken)
	s.mu.Lock()
	delete(s.failures, key)
	delete(s.lastErr, key)
	lock, ok := s.locks[key]
	if !ok {
		lock = &sync.Mutex{}
		s.locks[key] = lock
	}
	s.mu.Unlock()
	lock.Lock()
	defer lock.Unlock()
	token, permanent, err := s.exchange(ctx, account.Fields.Getenv, rawToken, key)
	if err != nil {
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
				log.Warn().Err(err).Msg("The Copilot token exchange failed; raw GitHub OAuth tokens are not sent directly for inference")
			} else {
				log.Warn().Err(err).Msg("The Copilot token exchange failed; falling back to the fine-grained GitHub token")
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

// Whether a 400 says the model left the exchanged token, which a new exchange fixes
func (s *source) Stale(account credentials.Account, failure *provider.APIError) bool {
	if account.Spec() != githubcopilotconfig.CopilotName {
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

// One exchange of the GitHub token through the proxy of the environment, tried three times unless GitHub refuses it. A failure isn't
// tried again for a while
func (s *source) exchange(ctx context.Context, env httpx.Env, githubToken, key string) (exchanged, bool, error) {
	s.mu.Lock()
	until := s.failures[key]
	s.mu.Unlock()
	if left := time.Until(until); left > 0 {
		return exchanged{}, false, fmt.Errorf("GitHub refused Copilot access a moment ago, so icebath waits %s before it asks again.", strs.About(left))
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
	memo := transientMemo
	if permanent {
		memo = permanentMemo
	}
	s.mu.Lock()
	s.failures[key] = time.Now().Add(memo)
	s.mu.Unlock()
	if permanent {
		return exchanged{}, true, credentials.Failed(githubcopilotconfig.CopilotName, "copilot_exchange_denied",
			fmt.Sprintf("GitHub refused Copilot token exchange: %v. Sign in to GitHub Copilot again in /providers.", last), lastStatus == 401, last)
	}
	return exchanged{}, false, fmt.Errorf("GitHub did not grant Copilot access after %d tries: %w", attempts, last)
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
		return exchanged{}, reply.Status, fmt.Errorf("GitHub answered with HTTP status %d", reply.Status)
	}
	payload, err := reply.JSON()
	if err != nil {
		return exchanged{}, reply.Status, err
	}
	token := exchanged{Token: credentials.Text(payload["token"])}
	if token.Token == "" {
		return exchanged{}, reply.Status, errors.New("GitHub granted Copilot access without sending a token")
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

// Address of the account's Copilot API from the proxy-ep field of the token, proxy made api. Empty when it names none
func account(token string) string {
	match := proxyEndpoint.FindStringSubmatch(token)
	if match == nil {
		return ""
	}
	host := strings.TrimRight(strings.TrimPrefix(strings.TrimPrefix(match[1], "https://"), "http://"), "/")
	if rest, ok := strings.CutPrefix(host, "proxy."); ok {
		host = "api." + rest
	}
	return "https://" + host
}

// GitHub device code sign-in for Copilot, the approved token checked against what the Copilot API takes
var SignIn = credentials.SignIn{Spec: githubcopilotconfig.CopilotName, Title: "GitHub account with a device code", Type: credentials.OAuth, Run: signIn}

func signIn(p *credentials.Prompter) (credentials.Signed, error) {
	client := credentials.Client(p.Env, 15*time.Second)
	header := map[string]string{"Accept": "application/json", "User-Agent": RequestUserAgent}
	reply, err := credentials.PostForm(p.Ctx, client, "https://github.com/login/device/code", url.Values{"client_id": {ClientID}, "scope": {"read:user"}}, header)
	if err != nil {
		return credentials.Signed{}, err
	}
	device, err := reply.JSON()
	if err != nil || reply.Status != 200 {
		return credentials.Signed{}, fmt.Errorf("GitHub refused to hand out a sign-in code, with HTTP status %d. Try again later.", reply.Status)
	}
	code, user := credentials.Text(device["device_code"]), credentials.Text(device["user_code"])
	if code == "" || user == "" {
		return credentials.Signed{}, errors.New("GitHub did not hand out a sign-in code. Try again later.")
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
	p.Pending("Waiting for you to approve the sign-in.")
	payload, err := credentials.Poll{
		Provider: githubcopilotconfig.CopilotName,
		Post: func() (*credentials.Reply, error) {
			return credentials.PostForm(p.Ctx, credentials.Client(p.Env, 10*time.Second), "https://github.com/login/oauth/access_token",
				url.Values{"client_id": {ClientID}, "device_code": {code}, "grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}}, header)
		},
		Expires: time.Duration(expires) * time.Second,
		// GitHub asks a little slower than the interval it names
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
