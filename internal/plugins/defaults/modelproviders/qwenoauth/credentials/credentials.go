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

// Client of the Qwen CLI's sign-in, and the endpoints it signs in at
const (
	ClientID  = "f0304373b74a44d2b584a3fb70ca9e56"
	TokenURL  = "https://chat.qwen.ai/api/v1/oauth2/token"
	DeviceURL = "https://chat.qwen.ai/api/v1/oauth2/device/code"
	scope     = "openid profile email model.completion"
	grant     = "urn:ietf:params:oauth:grant-type:device_code"
	// How long before its expiry a Qwen token is renewed
	skew         = 2 * time.Minute
	switchTo     = "Switch to a Qwen API key: add a provider that takes one in /providers, then pick its models in /model."
	discontinued = "Qwen no longer renews sign-ins of this kind, so this one can't be used again. " + switchTo
)

// Program a borrowed sign-in comes from, as its source reads
const qwenCLI = "Qwen CLI"

// Qwen sign-ins kept in accounts, otherwise the Qwen CLI's own, or a key from QWEN_API_KEY
type source struct{}

func Register(registry *credentials.Registry) {
	registry.Register(source{})
}

// Path of the Qwen CLI's sign-in
func CLIPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".qwen", "oauth_creds.json")
}

// Tokens of a Qwen sign-in as the Qwen CLI keeps them
type Tokens struct {
	Access   string `json:"access_token"`
	Refresh  string `json:"refresh_token"`
	Type     string `json:"token_type,omitempty"`
	Resource string `json:"resource_url,omitempty"`
	// Unix milliseconds
	Expiry int64 `json:"expiry_date,omitempty"`
}

// What a read of the Qwen CLI's sign-in found, or why it found none
type cliRead struct {
	tokens Tokens
	err    error
}

// Reads of the Qwen CLI's sign-in, by its path, read again once the file changes
var cliFiles credentials.Files[cliRead]

// The Qwen CLI's sign-in as last read while its file is as it was then, an error saying why when there is none to read
func readCLI() (Tokens, error) {
	path := CLIPath()
	read := cliFiles.Read(path, func() cliRead {
		tokens, err := loadCLI(path)
		return cliRead{tokens, err}
	})
	return read.tokens, read.err
}

// The Qwen CLI's sign-in in the file at the path, read now
func loadCLI(path string) (Tokens, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Tokens{}, failed("No Qwen CLI sign-in was found in "+path+", and the Qwen CLI no longer makes one. "+switchTo, "qwen_auth_missing", nil)
	}
	var tokens Tokens
	if err == nil {
		err = json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &tokens)
	}
	if err != nil {
		return Tokens{}, failed(fmt.Sprintf("The Qwen CLI sign-in in %s can't be read: %s.", path, err), "qwen_auth_read_failed", err)
	}
	return tokens, nil
}

// Writes the Qwen CLI's sign-in privately and at once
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

// Whether the provider may take the Qwen CLI's sign-in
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

// An account's own sign-in, or the Qwen CLI's sign-in for an account that uses it. Outside the accounts, a key from QWEN_API_KEY, otherwise
// the Qwen CLI's sign-in. The Qwen CLI's only while the provider may take it
func (source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != qwenoauthconfig.Name {
		return credentials.Credential{}, false
	}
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
	if !adopts(account) {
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

// Whether the sign-in the account uses expires within two minutes, or says nothing of when
func (s source) Due(account credentials.Account) bool {
	credential, ok := s.Credential(account)
	if !ok || credential.Auth != provider.AuthOAuth {
		return false
	}
	return credential.Expires.IsZero() || time.Now().Add(skew).After(credential.Expires)
}

// Whether the account holds its own Qwen sign-in whose refresh token rotates, so another profile can't share a copy of it
func (source) Rotates(account credentials.Account) bool {
	return account.Spec() == qwenoauthconfig.Name && account.Name != "" && account.Fields.GetString(qwenoauthconfig.RefreshToken) != ""
}

// Renews the sign-in the account uses: its own in icebath's account fields, or the Qwen CLI's file for borrowed accounts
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
		// The Qwen CLI or another icebath may have renewed it while the lock was waited for, so it is read as it is now
		cli, err := loadCLI(CLIPath())
		if err != nil {
			// The Qwen CLI makes no sign-in any more, so one that can't be read here is never had again: the failure says what to switch to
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

// Renews Qwen tokens at Qwen's token endpoint, through the proxy of the environment
func Refresh(ctx context.Context, env httpx.Env, tokens Tokens) (Tokens, error) {
	refresh := strings.TrimSpace(tokens.Refresh)
	if refresh == "" {
		return Tokens{}, failed(discontinued, credentials.Discontinued, errors.New("The Qwen sign-in keeps no refresh token."))
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {ClientID}}
	reply, err := credentials.PostForm(ctx, credentials.Client(env, 20*time.Second), TokenURL, form, map[string]string{"Accept": "application/json"})
	if err != nil {
		return Tokens{}, failed(discontinued, credentials.Discontinued, fmt.Errorf("icebath could not reach Qwen to renew the sign-in: %w.", err))
	}
	if reply.Status >= 400 {
		said := ""
		if body := reply.Text(); body != "" {
			said = " Qwen said: " + strs.Sentence(body)
		}
		if reply.Status >= 500 || reply.Status == http.StatusRequestTimeout || reply.Status == http.StatusTooManyRequests {
			failure := failed(discontinued, credentials.Discontinued, fmt.Errorf("Qwen could not renew the sign-in just now and answered with HTTP "+
				"status %d.%s", reply.Status, said))
			failure.RetryAfter, _ = reply.RetryAfter()
			return Tokens{}, failure
		}
		failure := failed(discontinued, credentials.Discontinued, fmt.Errorf("Qwen refused to renew the sign-in with HTTP status %d.%s", reply.Status, said))
		failure.Relogin = true
		return Tokens{}, failure
	}
	payload, err := reply.JSON()
	if err != nil {
		return Tokens{}, failed(discontinued, credentials.Discontinued, fmt.Errorf("Qwen's answer to renewing the sign-in can't be read: %w.", err))
	}
	return issued(payload, tokens)
}

// Tokens an answer of the token endpoint gave, what it left out kept from before
func issued(payload map[string]any, before Tokens) (Tokens, error) {
	access := credentials.Text(payload["access_token"])
	if access == "" {
		return Tokens{}, failed(discontinued, credentials.Discontinued, errors.New("Qwen answered the renewal without a new token, so the sign-in could not be renewed."))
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

// Sign-in to a Qwen account by device code, kept in icebath's own account fields
var SignIn = credentials.SignIn{Spec: qwenoauthconfig.Name, Title: "Qwen account", Type: credentials.OAuth, Run: signIn}

// The Qwen CLI's sign-in on this computer, used as it renews it
var QwenCLI = credentials.SignIn{Spec: qwenoauthconfig.Name, Title: "Qwen CLI sign-in on this computer", Type: "qwen-cli", Run: borrowed}

func signIn(p *credentials.Prompter) (credentials.Signed, error) {
	ctx := p.Ctx
	client := credentials.Client(p.Env, 20*time.Second)
	verifier, challenge := credentials.PKCE(32)
	header := map[string]string{"x-request-id": uuid.NewString(), "Accept": "application/json"}
	reply, err := credentials.PostForm(ctx, client, DeviceURL, url.Values{"client_id": {ClientID}, "scope": {scope}, "code_challenge": {challenge},
		"code_challenge_method": {"S256"}}, header)
	if err != nil {
		return credentials.Signed{}, failed(fmt.Sprintf("icebath could not ask Qwen for a sign-in code: %s.", err), "qwen_device_code_failed", err)
	}
	device, err := reply.JSON()
	if reply.Status != 200 || err != nil || credentials.Text(device["device_code"]) == "" || credentials.Text(device["user_code"]) == "" {
		return credentials.Signed{}, failed(fmt.Sprintf("Qwen refused to hand out a sign-in code, with HTTP status %d. Try again later.", reply.Status), "qwen_device_code_failed", nil)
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
			return credentials.Signed{}, failed(fmt.Sprintf("The connection to Qwen failed while waiting for your approval: %s.", err), "qwen_device_token_failed", err)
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
			return credentials.Signed{}, failed("The sign-in was not approved in time.", credentials.Expired, nil)
		case code == "access_denied":
			return credentials.Signed{}, failed("The sign-in was turned down at Qwen, so nothing was saved.", "access_denied", nil)
		case poll.Status != http.StatusOK || credentials.Text(body["access_token"]) == "":
			return credentials.Signed{}, failed("Qwen ended the sign-in. It said: "+strings.TrimSuffix(strs.Filled(credentials.Text(body["error_description"]), code, poll.Text()), ".")+".",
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
	return credentials.Signed{}, failed("The sign-in was not approved in time.", credentials.Expired, nil)
}

// Account that uses the Qwen CLI's sign-in, as the Qwen CLI renews it. The sign-in is read by the server, on its computer, so the server
// is the one that looks for it as it keeps the account, and refuses one it does not find
func borrowed(*credentials.Prompter) (credentials.Signed, error) {
	return credentials.Signed{Fields: map[string]any{providerconfig.Program: qwenCLI}}, nil
}

// Why an account that uses the Qwen CLI's sign-in has none: the setting that turns it off, the provider leaving it out, or no sign-in
// where the Qwen CLI keeps it
func (source) Why(account credentials.Account) (string, bool) {
	if account.Spec() != qwenoauthconfig.Name || account.Name == "" || account.Program() != qwenCLI {
		return "", false
	}
	label := account.Provider.Label()
	if account.Ignores(qwenCLI) {
		return "It uses the sign-in of the Qwen CLI, which " + label + " leaves out until you turn it on again.", true
	}
	if _, err := readCLI(); err != nil {
		return "It uses the sign-in of the Qwen CLI. " + err.Error(), true
	}
	return "The sign-in of the Qwen CLI in " + CLIPath() + " holds no token. " + switchTo, true
}
