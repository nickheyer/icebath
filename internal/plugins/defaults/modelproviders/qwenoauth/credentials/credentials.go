package credentials

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	qwenoauthconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/qwenoauth/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Qwen OAuth client ID, endpoints, and deprecation messages.
const (
	ClientID  = "f0304373b74a44d2b584a3fb70ca9e56"
	TokenURL  = "https://chat.qwen.ai/api/v1/oauth2/token"
	DeviceURL = "https://chat.qwen.ai/api/v1/oauth2/device/code"
	scope     = "openid profile email model.completion"
	grant     = "urn:ietf:params:oauth:grant-type:device_code"
	// skew is how early a Qwen token is refreshed before expiry.
	skew         = 2 * time.Minute
	switchTo     = "Switch to a Qwen API key: configure a Qwen API-key provider in /providers and select its models in /model."
	discontinued = "Qwen no longer supports refreshing OAuth sign-ins of this type. " + switchTo
)

// qwenCLI identifies credentials imported from the external Qwen CLI.
const qwenCLI = "Qwen CLI"

// source resolves Qwen credentials from saved OAuth accounts, QWEN_API_KEY, or the Qwen CLI.
type source struct{}

func Register(registry *credentials.Registry) {
	registry.Register(source{})
}

// CLIPath returns the path to the Qwen CLI's OAuth credentials file.
func CLIPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".qwen", "oauth_creds.json")
}

// Tokens represents the OAuth token payload stored by the Qwen CLI.
type Tokens struct {
	Access   string `json:"access_token"`
	Refresh  string `json:"refresh_token"`
	Type     string `json:"token_type,omitempty"`
	Resource string `json:"resource_url,omitempty"`
	// Unix milliseconds
	Expiry int64 `json:"expiry_date,omitempty"`
}

// cliRead caches the result of reading the Qwen CLI credentials file.
type cliRead struct {
	tokens Tokens
	err    error
}

// cliFiles caches Qwen CLI credential reads keyed by file path.
var cliFiles credentials.Files[cliRead]

// readCLI returns cached Qwen CLI tokens, reloading if the file changed.
func readCLI() (Tokens, error) {
	path := CLIPath()
	read := cliFiles.Read(path, func() cliRead {
		tokens, err := loadCLI(path)
		return cliRead{tokens, err}
	})
	return read.tokens, read.err
}

// loadCLI reads and parses Qwen CLI tokens from path.
func loadCLI(path string) (Tokens, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Tokens{}, failed("No Qwen CLI credentials found at "+path+", and Qwen CLI no longer issues them. "+switchTo, "qwen_auth_missing", nil)
	}
	var tokens Tokens
	if err == nil {
		err = json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &tokens)
	}
	if err != nil {
		return Tokens{}, failed(fmt.Sprintf("Could not read Qwen CLI credentials at %s: %s.", path, err), "qwen_auth_read_failed", err)
	}
	return tokens, nil
}

// writeCLI atomically writes updated tokens to the Qwen CLI credentials file.
func writeCLI(tokens Tokens) (string, error) {
	path := CLIPath()
	encoded, err := json.MarshalIndent(tokens, "", "  ")
	if err != nil {
		return path, err
	}
	err = fsx.Write(path, encoded, 0o600)
	cliFiles.Forget(path)
	return path, err
}

func failed(message, code string, cause error) *credentials.AuthError {
	return credentials.Failed(qwenoauthconfig.Name, code, message, false, cause)
}

// adopts reports whether the account allows using Qwen CLI credentials.
func adopts(account credentials.Account) bool {
	return !account.Ignores(qwenCLI)
}

// resourceBaseURL turns a Qwen OAuth resource_url (host or URL) into an HTTPS /v1 base URL.
func resourceBaseURL(raw string) string {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" {
		return ""
	}
	if !strings.HasSuffix(strings.TrimRight(parsed.Path, "/"), "/v1") {
		parsed.Path = strings.TrimRight(parsed.Path, "/") + "/v1"
	}
	return strings.TrimRight(parsed.String(), "/")
}

// Credential resolves Qwen credentials from saved OAuth tokens, QWEN_API_KEY, or the Qwen CLI.
func (source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != qwenoauthconfig.Name {
		return credentials.Credential{}, false
	}
	configured := account.Name != "" || account.Provider.Settings.Prefix() != ""
	if account.Name != "" {
		if token := strings.TrimSpace(account.Fields.GetString(qwenoauthconfig.AccessToken)); token != "" {
			base := ""
			if !account.Provider.Address.Set {
				base = resourceBaseURL(account.Fields.GetString(qwenoauthconfig.ResourceURL))
			}
			return credentials.Credential{APIKey: token, BaseURL: base, Auth: provider.AuthOAuth, Origin: credentials.Saved,
				Expires: millis(int64(account.Fields.GetInt(qwenoauthconfig.Expiry))), Identity: credentials.Identity(token)}, true
		}
		if account.Program() != qwenCLI {
			return credentials.Credential{}, false
		}
	} else if found, ok := account.Lookup("", qwenoauthconfig.APIKeyEnv); ok {
		found.Auth = provider.AuthAPIKey
		return found, true
	}
	if !configured || !adopts(account) {
		return credentials.Credential{}, false
	}
	tokens, err := readCLI()
	if err != nil || strings.TrimSpace(tokens.Access) == "" {
		return credentials.Credential{}, false
	}
	base := ""
	if !account.Provider.Address.Set {
		base = resourceBaseURL(tokens.Resource)
	}
	access := strings.TrimSpace(tokens.Access)
	return credentials.Credential{APIKey: access, BaseURL: base, Auth: provider.AuthOAuth, Origin: credentials.External, Source: qwenCLI,
		Expires: millis(tokens.Expiry), Identity: cmp.Or(credentials.Identity(access), credentials.Fingerprint(strings.TrimSpace(tokens.Refresh)))}, true
}

func millis(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// Due reports whether the account's OAuth token is expired, missing an expiry, or within the refresh window.
func (s source) Due(account credentials.Account) bool {
	credential, ok := s.Credential(account)
	if !ok || credential.Auth != provider.AuthOAuth {
		return false
	}
	return credential.Expires.IsZero() || time.Now().Add(skew).After(credential.Expires)
}

// Rotates reports whether the account stores a rotating Qwen refresh token.
func (source) Rotates(account credentials.Account) bool {
	return account.Spec() == qwenoauthconfig.Name && account.Name != "" && account.Fields.GetString(qwenoauthconfig.RefreshToken) != ""
}

// Renew refreshes the account's OAuth token in icebath storage or the Qwen CLI file.
func (s source) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	credential, ok := s.Credential(account)
	if account.Spec() != qwenoauthconfig.Name || !ok || credential.Auth != provider.AuthOAuth {
		return false, nil
	}
	if credential.Origin == credentials.External {
		unlock, err := fsx.Lock(ctx, strings.TrimSuffix(CLIPath(), ".json")+".lock", 25*time.Second)
		if err != nil {
			return true, err
		}
		defer unlock()
		// Re-read the file after acquiring the lock in case another process already refreshed it.
		cli, err := loadCLI(CLIPath())
		if err != nil {
			// Missing or unreadable CLI credentials cannot be recreated; surface the discontinuation error.
			return true, failed(discontinued, credentials.Discontinued, err)
		}
		if access := strings.TrimSpace(cli.Access); access != "" && access != credential.APIKey && cli.Expiry > 0 &&
			time.Now().Add(skew).Before(time.UnixMilli(cli.Expiry)) {
			return true, nil
		}
		renewed, err := Refresh(ctx, account.Fields.Getenv, cli)
		if err != nil {
			return true, err
		}
		_, err = writeCLI(renewed)
		return true, err
	}
	own := Tokens{Access: account.Fields.GetString(qwenoauthconfig.AccessToken), Refresh: account.Fields.GetString(qwenoauthconfig.RefreshToken),
		Resource: account.Fields.GetString(qwenoauthconfig.ResourceURL), Expiry: int64(account.Fields.GetInt(qwenoauthconfig.Expiry))}
	renewed, err := Refresh(ctx, account.Fields.Getenv, own)
	if err != nil {
		return true, err
	}
	return true, account.Rewrite(renewed.fields())
}

func (t Tokens) fields() map[string]any {
	return map[string]any{qwenoauthconfig.AccessToken: t.Access, qwenoauthconfig.RefreshToken: t.Refresh, qwenoauthconfig.ResourceURL: t.Resource,
		qwenoauthconfig.Expiry: t.Expiry}
}

// Refresh exchanges a Qwen refresh token for a new access token.
func Refresh(ctx context.Context, env httpx.Env, tokens Tokens) (Tokens, error) {
	refresh := strings.TrimSpace(tokens.Refresh)
	if refresh == "" {
		return Tokens{}, failed(discontinued, credentials.Discontinued, errors.New("missing Qwen refresh token"))
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {ClientID}}
	reply, err := credentials.PostForm(ctx, credentials.Client(env, 20*time.Second), TokenURL, form, map[string]string{"Accept": "application/json"})
	if err != nil {
		return Tokens{}, failed(discontinued, credentials.Discontinued, fmt.Errorf("failed to reach Qwen token endpoint: %w", err))
	}
	if reply.Status >= 400 {
		detail := ""
		if body := reply.Text(); body != "" {
			detail = " Qwen returned: " + strs.Sentence(body)
		}
		if reply.Status >= 500 || reply.Status == http.StatusRequestTimeout || reply.Status == http.StatusTooManyRequests {
			failure := failed(discontinued, credentials.Discontinued, fmt.Errorf("Qwen failed to refresh token (HTTP %d).%s", reply.Status, detail))
			failure.RetryAfter, _ = reply.RetryAfter()
			return Tokens{}, failure
		}
		failure := failed(discontinued, credentials.Discontinued, fmt.Errorf("Qwen rejected token refresh (HTTP %d).%s", reply.Status, detail))
		failure.Relogin = true
		return Tokens{}, failure
	}
	payload, err := reply.JSON()
	if err != nil {
		return Tokens{}, failed(discontinued, credentials.Discontinued, fmt.Errorf("invalid Qwen token refresh response: %w", err))
	}
	return issued(payload, tokens)
}

// issued parses a token endpoint response, preserving prior values for omitted fields.
func issued(payload map[string]any, before Tokens) (Tokens, error) {
	access := credentials.Text(payload["access_token"])
	if access == "" {
		return Tokens{}, failed(discontinued, credentials.Discontinued, errors.New("Qwen refresh response missing access_token"))
	}
	seconds, ok := config.Whole(payload["expires_in"])
	if !ok {
		seconds = 6 * 60 * 60
	}
	return Tokens{Access: access, Refresh: strs.Filled(credentials.Text(payload["refresh_token"]), strings.TrimSpace(before.Refresh)),
		Type:     strs.Filled(credentials.Text(payload["token_type"]), before.Type, "Bearer"),
		Resource: strs.Filled(credentials.Text(payload["resource_url"]), before.Resource, "portal.qwen.ai"),
		Expiry:   time.Now().UnixMilli() + int64(max(1, seconds))*1000}, nil
}

// SignIn runs the Qwen OAuth device-code flow and stores tokens in icebath.
var SignIn = credentials.SignIn{Spec: qwenoauthconfig.Name, Title: "Qwen account", Type: credentials.OAuth, Run: signIn}

// QwenCLI reuses the existing Qwen CLI credentials on this machine.
var QwenCLI = credentials.SignIn{Spec: qwenoauthconfig.Name, Title: "Qwen CLI sign-in on this computer", Type: "qwen-cli", Run: borrowed}

func signIn(p *credentials.Prompter) (credentials.Signed, error) {
	ctx := p.Ctx
	client := credentials.Client(p.Env, 20*time.Second)
	verifier, challenge := credentials.PKCE(32)
	header := map[string]string{"x-request-id": uuid.NewString(), "Accept": "application/json"}
	reply, err := credentials.PostForm(ctx, client, DeviceURL, url.Values{"client_id": {ClientID}, "scope": {scope}, "code_challenge": {challenge},
		"code_challenge_method": {"S256"}}, header)
	if err != nil {
		return credentials.Signed{}, failed(fmt.Sprintf("Failed to request a Qwen sign-in code: %s.", err), "qwen_device_code_failed", err)
	}
	device, err := reply.JSON()
	if reply.Status != 200 || err != nil || credentials.Text(device["device_code"]) == "" || credentials.Text(device["user_code"]) == "" {
		return credentials.Signed{}, failed(fmt.Sprintf("Qwen refused to issue a sign-in code (HTTP %d). Try again later.", reply.Status), "qwen_device_code_failed", nil)
	}
	p.Instructions(strs.Filled(credentials.Text(device["verification_uri_complete"]), credentials.Text(device["verification_uri"])), credentials.Text(device["user_code"]))
	expires, ok := config.Whole(device["expires_in"])
	if !ok || expires <= 0 {
		expires = 600
	}
	p.Pending("Waiting for you to approve the sign-in.")
	deadline := time.Now().Add(time.Duration(expires) * time.Second)
	interval := 2 * time.Second
	if asked, ok := config.Whole(device["interval"]); ok && asked > 0 {
		interval = max(interval, time.Duration(asked)*time.Second)
	}
	for time.Now().Before(deadline) {
		if err := credentials.Sleep(ctx, min(interval, time.Until(deadline))); err != nil {
			return credentials.Signed{}, err
		}
		if !time.Now().Before(deadline) {
			break
		}
		poll, err := credentials.PostForm(ctx, client, TokenURL, url.Values{"grant_type": {grant}, "client_id": {ClientID},
			"device_code": {credentials.Text(device["device_code"])}, "code_verifier": {verifier}}, map[string]string{"Accept": "application/json"})
		if err != nil {
			if ctx.Err() != nil {
				return credentials.Signed{}, errors.Join(credentials.ErrCancelled, ctx.Err())
			}
			return credentials.Signed{}, failed(fmt.Sprintf("Connection to Qwen failed while waiting for approval: %s.", err), "qwen_device_token_failed", err)
		}
		body, _ := poll.JSON()
		switch code := credentials.Text(body["error"]); {
		case poll.Status == http.StatusBadRequest && code == "authorization_pending":
			continue
		case (poll.Status == http.StatusBadRequest || poll.Status == http.StatusTooManyRequests) && code == "slow_down":
			interval = min(interval+5*time.Second, 30*time.Second)
			if asked, ok := config.Whole(body["interval"]); ok && asked > 0 {
				interval = max(interval, time.Duration(asked)*time.Second)
			}
			continue
		case poll.Status == http.StatusTooManyRequests:
			if wait, ok := poll.RetryAfter(); ok {
				interval = min(max(interval, wait), time.Minute)
			} else {
				interval = min(interval+5*time.Second, 30*time.Second)
			}
			continue
		case code == "expired_token":
			return credentials.Signed{}, failed("Sign-in was not approved in time.", credentials.Expired, nil)
		case code == "access_denied":
			return credentials.Signed{}, failed("Sign-in was denied at Qwen; nothing was saved.", "access_denied", nil)
		case poll.Status != http.StatusOK || credentials.Text(body["access_token"]) == "":
			return credentials.Signed{}, failed("Qwen rejected the sign-in: "+strings.TrimSuffix(strs.Filled(credentials.Text(body["error_description"]), code, poll.Text()), ".")+".",
				"qwen_device_token_failed", nil)
		}
		tokens := Tokens{Access: credentials.Text(body["access_token"]), Refresh: credentials.Text(body["refresh_token"]), Type: credentials.Text(body["token_type"]),
			Resource: credentials.Text(body["resource_url"])}
		if seconds, ok := config.Whole(body["expires_in"]); ok && seconds > 0 {
			tokens.Expiry = time.Now().UnixMilli() + int64(seconds)*1000
		}
		p.Say("✓ You are signed in to Qwen.")
		return credentials.Signed{Fields: tokens.fields(), Identity: cmp.Or(credentials.Identity(tokens.Access), credentials.Identity(credentials.Text(body["id_token"])))}, nil
	}
	return credentials.Signed{}, failed("Sign-in was not approved in time.", credentials.Expired, nil)
}

// borrowed configures an account to read credentials from the local Qwen CLI.
func borrowed(*credentials.Prompter) (credentials.Signed, error) {
	return credentials.Signed{Fields: map[string]any{providerconfig.Program: qwenCLI}}, nil
}

// Why explains why a Qwen CLI-backed account has no active credentials.
func (source) Why(account credentials.Account) (string, bool) {
	if account.Spec() != qwenoauthconfig.Name || account.Name == "" || account.Program() != qwenCLI {
		return "", false
	}
	label := account.Provider.Label()
	if account.Ignores(qwenCLI) {
		return "This account uses the Qwen CLI sign-in, which " + label + " excludes until re-enabled.", true
	}
	if _, err := readCLI(); err != nil {
		return "This account uses the Qwen CLI sign-in. " + err.Error(), true
	}
	return "The Qwen CLI credentials at " + CLIPath() + " contain no access token. " + switchTo, true
}
