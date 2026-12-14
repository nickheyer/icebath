package credentials

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	skew       = 2 * time.Minute
	probeEvery = 5 * time.Minute
)

// Codex CLI OAuth client ID and endpoints.
const (
	ClientID    = "app_EMoamEEZ73f0CkXaXp7hrann"
	Issuer      = "https://auth.openai.com"
	TokenURL    = Issuer + "/oauth/token"
	Authorize   = Issuer + "/oauth/authorize"
	RateLimited = "codex_rate_limited"
)

// Error message returned by Codex when a model is not included in the account's ChatGPT plan.
const unplanned = "model is not supported when using codex with a chatgpt account"

type source struct {
	mu          sync.Mutex
	probes      map[string]probe
	uncommitted map[string]Tokens
}

func (s *source) lookupUncommitted(refresh string) (Tokens, bool) {
	refresh = strings.TrimSpace(refresh)
	if refresh == "" {
		return Tokens{}, false
	}
	s.mu.Lock()
	pending, ok := s.uncommitted[refresh]
	s.mu.Unlock()
	return pending, ok
}

func (s *source) saveUncommitted(spent string, next Tokens) {
	spent = strings.TrimSpace(spent)
	if spent == "" || strings.TrimSpace(next.Access) == "" {
		return
	}
	s.mu.Lock()
	if s.uncommitted == nil {
		s.uncommitted = map[string]Tokens{}
	}
	s.uncommitted[spent] = next
	s.mu.Unlock()
}

func (s *source) clearUncommitted(keys ...string) {
	s.mu.Lock()
	for _, key := range keys {
		if trimmed := strings.TrimSpace(key); trimmed != "" {
			delete(s.uncommitted, trimmed)
		}
	}
	s.mu.Unlock()
}

func (s *source) effectiveTokens(account credentials.Account) (access, refresh string) {
	configRefresh := strings.TrimSpace(account.Fields.GetString(openaiconfig.RefreshToken))
	if pending, ok := s.lookupUncommitted(configRefresh); ok && strings.TrimSpace(pending.Access) != "" {
		return strings.TrimSpace(pending.Access), strings.TrimSpace(pending.Refresh)
	}
	return strings.TrimSpace(account.Fields.GetString(openaiconfig.AccessToken)), configRefresh
}

// Excludes reports whether OpenAI rejected a model because the account's ChatGPT plan does not include it.
func (s *source) Excludes(account credentials.Account, failure *provider.APIError) bool {
	return account.Spec() == openaiconfig.Name && strings.Contains(strings.ToLower(failure.Message), unplanned)
}

type probe struct {
	at       time.Time
	restored bool
}

// Register registers ChatGPT OAuth, Codex CLI borrowed sign-in, and API key credentials for openai.
func Register(registry *credentials.Registry) {
	registry.Register(&source{probes: map[string]probe{}, uncommitted: map[string]Tokens{}})
	registry.Register(&borrowed{})
	registry.Register(credentials.Keyed{Provider: openaiconfig.Name, Variables: []string{openaiconfig.APIKeyEnv}})
}

// Inference returns the base URL for an OpenAI OAuth account.
func Inference(account credentials.Account) string {
	base, _ := openaiconfig.OAuthBaseURL(account.Provider.Spec.BaseURL, account.Provider.Address, account.Provider.Settings, account.Fields.Getenv)
	return base
}

func (s *source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != openaiconfig.Name || account.Name == "" {
		return credentials.Credential{}, false
	}
	token, _ := s.effectiveTokens(account)
	if token == "" {
		return credentials.Credential{}, false
	}
	return credentials.Credential{APIKey: token, BaseURL: Inference(account), Auth: provider.AuthOAuth, Origin: credentials.Saved,
		Headers: openaiconfig.AccountHeaders(token), Expires: credentials.JWTExpiry(token), Identity: Identity(token)}, true
}

// Identity identifies a ChatGPT token by email, otherwise by ChatGPT account ID.
func Identity(token string) string {
	if email := credentials.Identity(token); email != "" {
		return email
	}
	claims := credentials.Claims(token)
	if profile, ok := claims["https://api.openai.com/profile"].(map[string]any); ok {
		if email, ok := profile["email"].(string); ok && strings.TrimSpace(email) != "" {
			return strings.TrimSpace(email)
		}
	}
	if auth, ok := claims["https://api.openai.com/auth"].(map[string]any); ok {
		if id, ok := auth["chatgpt_account_id"].(string); ok && strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id)
		}
	}
	return ""
}

func (s *source) Due(account credentials.Account) bool {
	if account.Spec() != openaiconfig.Name || account.Name == "" {
		return false
	}
	access, refresh := s.effectiveTokens(account)
	if refresh == "" {
		return false
	}
	expires := credentials.JWTExpiry(access)
	return !expires.IsZero() && time.Now().Add(skew).After(expires)
}

func (s *source) Rotates(account credentials.Account) bool {
	return account.Spec() == openaiconfig.Name && account.Name != "" && account.Fields.GetString(openaiconfig.RefreshToken) != ""
}

func (s *source) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if account.Spec() != openaiconfig.Name || account.Name == "" {
		return false, nil
	}
	configRefresh := strings.TrimSpace(account.Fields.GetString(openaiconfig.RefreshToken))
	if configRefresh == "" {
		return false, nil
	}
	refresh := configRefresh
	if pending, ok := s.lookupUncommitted(configRefresh); ok {
		expires := credentials.JWTExpiry(pending.Access)
		if expires.IsZero() || !time.Now().Add(skew).After(expires) {
			err := account.Rewrite(map[string]any{openaiconfig.AccessToken: pending.Access, openaiconfig.RefreshToken: pending.Refresh,
				openaiconfig.LastRefresh: pending.Refreshed})
			if err == nil {
				s.clearUncommitted(configRefresh)
			}
			return true, err
		}
		refresh = strings.TrimSpace(pending.Refresh)
		if refresh == "" {
			return false, nil
		}
	}
	tokens, err := Refresh(ctx, account.Fields.Getenv, refresh, account.Provider.Label(), timeout(account))
	if err != nil {
		return true, err
	}
	if err := account.Rewrite(map[string]any{openaiconfig.AccessToken: tokens.Access, openaiconfig.RefreshToken: tokens.Refresh,
		openaiconfig.LastRefresh: tokens.Refreshed}); err != nil {
		s.saveUncommitted(configRefresh, tokens)
		if refresh != configRefresh {
			s.saveUncommitted(refresh, tokens)
		}
		return true, err
	}
	s.clearUncommitted(configRefresh, refresh)
	return true, nil
}

func (s *source) Restored(ctx context.Context, account credentials.Account, status credentials.Status) bool {
	if account.Spec() != openaiconfig.Name || account.Name == "" {
		return false
	}
	text := strings.ToLower(status.Reason + " " + status.Message)
	limited := status.Code == 429 || status.Verdict == provider.ReasonRateLimit || status.Kind == credentials.CooldownQuota ||
		status.Kind == credentials.CooldownWindow || status.Kind == credentials.CooldownTransient
	if status.State != credentials.Exhausted || !limited && !strings.Contains(text, "rate_limit") && !strings.Contains(text, "usage_limit") &&
		!strings.Contains(text, "quota") && !strings.Contains(text, "rate limit") && !strings.Contains(text, "usage limit") {
		return false
	}
	token, _ := s.effectiveTokens(account)
	if token == "" || len(credentials.Claims(token)) == 0 {
		return false
	}
	sum := sha256.Sum256([]byte(token))
	key := hex.EncodeToString(sum[:8])
	s.mu.Lock()
	last, ok := s.probes[key]
	s.mu.Unlock()
	if ok && time.Since(last.at) < probeEvery {
		return last.restored
	}
	restored := quotaBack(ctx, account.Fields.Getenv, token, Inference(account))
	s.mu.Lock()
	s.probes[key] = probe{at: time.Now(), restored: restored}
	s.mu.Unlock()
	return restored
}

func quotaBack(ctx context.Context, env httpx.Env, token, base string) bool {
	normalized := strings.TrimSuffix(openaiconfig.CodexBase(base, env), "/codex")
	if normalized == "" {
		normalized = strings.TrimSuffix(openaiconfig.CodexBaseURL, "/codex")
	}
	address := normalized + "/api/codex/usage"
	if strings.Contains(normalized, "/backend-api") {
		address = normalized + "/wham/usage"
	}
	header := map[string]string{"Accept": "application/json", "User-Agent": "codex-cli"}
	maps.Copy(header, provider.Route{Auth: provider.AuthOAuth}.ModelsKeyForm().Headers(token))
	for name, value := range openaiconfig.AccountHeaders(token) {
		header[name] = value
	}
	reply, err := credentials.Get(ctx, credentials.Client(env, 10*time.Second), address, header)
	if err != nil || reply.Status < 200 || reply.Status > 299 {
		return false
	}
	payload, err := reply.JSON()
	if err != nil {
		return false
	}
	windows := []any{payload["rate_limit"]}
	if extras, ok := payload["additional_rate_limits"].([]any); ok {
		for _, extra := range extras {
			if limits, ok := extra.(map[string]any); ok {
				windows = append(windows, limits["rate_limit"])
			}
		}
	}
	worst, known := 0.0, false
	for _, limits := range windows {
		limits, _ := limits.(map[string]any)
		for _, position := range []string{"primary_window", "secondary_window"} {
			window, _ := limits[position].(map[string]any)
			if used, ok := window["used_percent"].(float64); ok {
				worst, known = max(worst, used), true
			}
		}
	}
	return known && worst < 100
}

type Tokens struct {
	Access    string
	Refresh   string
	Refreshed string
	ID        string
}

func timeout(account credentials.Account) time.Duration {
	return max(account.Provider.Settings.GetDuration(openaiconfig.RefreshTimeout), 5*time.Second)
}

// Refresh renews ChatGPT OAuth tokens using the refresh token.
func Refresh(ctx context.Context, env httpx.Env, refresh, label string, wait time.Duration) (Tokens, error) {
	if strings.TrimSpace(refresh) == "" {
		return Tokens{}, failed("This ChatGPT sign-in cannot be refreshed automatically. "+credentials.Relogin(label), "codex_auth_missing_refresh_token", true)
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {ClientID}}
	header := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	reply, unset, err := unsent(ctx, func(ctx context.Context) (*credentials.Reply, error) {
		return credentials.PostForm(ctx, credentials.Client(env, wait), TokenURL, form, header)
	})
	if unset && handshake(err) && ctx.Err() == nil {
		reply, err = credentials.PostForm(ctx, credentials.Compact(env, wait), TokenURL, form, header)
	}
	if err != nil {
		return Tokens{}, err
	}
	switch {
	case reply.Status == 429:
		message := "Your ChatGPT plan usage limit was reached, but your sign-in is still valid. Try again after the limit resets."
		failure := failed(message, RateLimited, false)
		if wait, ok := reply.RetryAfter(); ok {
			failure.Message = "Your ChatGPT plan usage limit was reached, but your sign-in is still valid. Try again in " +
				strs.About(wait) + "."
			failure.RetryAfter = wait
		}
		return Tokens{}, failure
	case reply.Status != 200:
		return Tokens{}, refusal(reply, label)
	}
	payload, err := reply.JSON()
	if err != nil {
		return Tokens{}, failed("Could not parse OpenAI's token refresh response.", "codex_refresh_invalid_json", false)
	}
	access, _ := payload["access_token"].(string)
	if access = strings.TrimSpace(access); access == "" {
		return Tokens{}, failed("OpenAI's token refresh response did not include an access token. Sign in again.", "codex_refresh_missing_access_token", true)
	}
	tokens := Tokens{Access: access, Refresh: strings.TrimSpace(refresh), Refreshed: time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")}
	if next, _ := payload["refresh_token"].(string); strings.TrimSpace(next) != "" {
		tokens.Refresh = strings.TrimSpace(next)
	}
	if id, _ := payload["id_token"].(string); strings.TrimSpace(id) != "" {
		tokens.ID = strings.TrimSpace(id)
	}
	return tokens, nil
}

func refusal(reply *credentials.Reply, label string) *credentials.AuthError {
	code, message := "codex_refresh_failed", fmt.Sprintf("OpenAI rejected the token refresh request (HTTP %d).", reply.Status)
	if payload, err := reply.JSON(); err == nil {
		switch detail := payload["error"].(type) {
		case map[string]any:
			code = cmp.Or(credentials.Text(detail["code"]), credentials.Text(detail["type"]), code)
			if text := credentials.Text(detail["message"]); text != "" {
				message = "OpenAI rejected the token refresh request: " + strs.Sentence(text)
			}
		case string:
			if strings.TrimSpace(detail) != "" {
				code = strings.TrimSpace(detail)
				if text := cmp.Or(credentials.Text(payload["error_description"]), credentials.Text(payload["message"])); text != "" {
					message = "OpenAI rejected the token refresh request: " + strs.Sentence(text)
				}
			}
		}
	}
	if code == "refresh_token_reused" {
		message = "Another tool (such as Codex CLI or the VS Code extension) already used this refresh token. " + credentials.Relogin(label)
	}
	relogin := code == "invalid_grant" || code == "invalid_token" || code == "invalid_request" || code == "refresh_token_reused" ||
		reply.Status == 401 || reply.Status == 403
	return failed(message, code, relogin)
}

func failed(message, code string, relogin bool) *credentials.AuthError {
	return credentials.Failed(openaiconfig.Name, code, message, relogin, nil)
}
