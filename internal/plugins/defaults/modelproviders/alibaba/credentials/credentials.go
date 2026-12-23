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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	alibabaconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/alibaba/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Qwen OAuth client ID, endpoints, and discontinuation messages.
const (
	ClientID  = "f0304373b74a44d2b584a3fb70ca9e56"
	TokenURL  = "https://chat.qwen.ai/api/v1/oauth2/token"
	DeviceURL = "https://chat.qwen.ai/api/v1/oauth2/device/code"
	scope     = "openid profile email model.completion"
	grant     = "urn:ietf:params:oauth:grant-type:device_code"
	// skew is how early a Qwen token is refreshed before expiry.
	skew         = 2 * time.Minute
	switchTo     = "Switch to an API key with /providers connect <provider> key <key>, then pick its models with /model."
	discontinued = "Qwen no longer supports refreshing OAuth sign-ins of this type. " + switchTo
)

// qwenCLI identifies credentials imported from the external Qwen CLI.
const qwenCLI = "Qwen CLI"

// source resolves Alibaba Cloud credentials for DashScope API keys, Coding Plan, Token Plan, Qwen OAuth, and Qwen CLI.
type source struct{}

func Register(registry *credentials.Registry) {
	registry.Register(source{})
}

// CLIPath returns the path to the Qwen CLI's OAuth credentials file.
func CLIPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".qwen", "oauth_creds.json")
}

// Tokens represents the OAuth token payload stored by Qwen OAuth and Qwen CLI.
type Tokens struct {
	Access   string `json:"access_token"`
	Refresh  string `json:"refresh_token"`
	Type     string `json:"token_type,omitempty"`
	Resource string `json:"resource_url,omitempty"`
	// Unix milliseconds.
	Expiry int64 `json:"expiry_date,omitempty"`
}

type cliRead struct {
	tokens Tokens
	err    error
}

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
		return Tokens{}, failed("No Qwen CLI credentials were found at "+path+" on the computer icebath runs on, and Qwen CLI no longer "+
			"issues them. "+switchTo, "qwen_auth_missing", nil)
	}
	var tokens Tokens
	if err == nil {
		err = json.Unmarshal(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")), &tokens)
	}
	if err != nil {
		return Tokens{}, failed(fmt.Sprintf("Could not read the Qwen CLI credentials at %s on the computer icebath runs on: %s.", path,
			strings.TrimSuffix(err.Error(), ".")), "qwen_auth_read_failed", err)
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
	return credentials.Failed(alibabaconfig.Name, code, message, false, cause)
}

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

// envPlan maps fallback API key environment variables to their default account type and region.
var envPlans = []struct {
	variable    string
	accountType string
	region      string
}{
	{alibabaconfig.DashScopeAPIKeyEnv, alibabaconfig.TypeAPIKey, alibabaconfig.RegionIntl},
	{alibabaconfig.CodingPlanAPIKeyEnv, alibabaconfig.TypeCodingPlan, alibabaconfig.RegionIntl},
	{alibabaconfig.CodingPlanCNAPIKeyEnv, alibabaconfig.TypeCodingPlan, alibabaconfig.RegionCN},
	{alibabaconfig.TokenPlanAPIKeyEnv, alibabaconfig.TypeTokenPlan, alibabaconfig.RegionIntl},
	{alibabaconfig.TokenPlanCNAPIKeyEnv, alibabaconfig.TypeTokenPlan, alibabaconfig.RegionCN},
	{alibabaconfig.QwenAPIKeyEnv, alibabaconfig.TypeQwenOAuth, alibabaconfig.RegionIntl},
}

// Credential resolves Alibaba Cloud credentials from saved API keys, saved Qwen OAuth tokens, environment variables, or Qwen CLI.
func (source) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != alibabaconfig.Name {
		return credentials.Credential{}, false
	}
	configured := account.Name != "" || account.Provider.Settings.Prefix() != ""
	if account.Name != "" {
		if token := strings.TrimSpace(account.Fields.GetString(alibabaconfig.AccessToken)); token != "" {
			base := ""
			if !account.Provider.Address.Set {
				base = cmp.Or(resourceBaseURL(account.Fields.GetString(alibabaconfig.ResourceURL)),
					alibabaconfig.Endpoint(alibabaconfig.TypeQwenOAuth, alibabaconfig.RegionIntl, account.Fields.LookupEnv))
			}
			return credentials.Credential{APIKey: token, BaseURL: base, Auth: provider.AuthOAuth, Origin: credentials.Saved,
				Expires: millis(int64(account.Fields.GetInt(alibabaconfig.Expiry))), Identity: credentials.Identity(token)}, true
		}
		if account.Program() == qwenCLI {
			return externalCLI(account)
		}
		if found, ok := account.Lookup(providerconfig.APIKeyField); ok {
			found.Auth = provider.AuthAPIKey
			if !account.Provider.Address.Set {
				plan := account.Fields.GetString(alibabaconfig.AccountType)
				region := account.Fields.GetString(alibabaconfig.Region)
				found.BaseURL = alibabaconfig.Endpoint(plan, region, account.Fields.LookupEnv)
			}
			return found, true
		}
		return credentials.Credential{}, false
	}
	for _, entry := range envPlans {
		if found, ok := account.Lookup("", entry.variable); ok {
			found.Auth = provider.AuthAPIKey
			if !account.Provider.Address.Set {
				found.BaseURL = alibabaconfig.Endpoint(entry.accountType, entry.region, account.Fields.LookupEnv)
			}
			return found, true
		}
	}
	if !configured {
		return credentials.Credential{}, false
	}
	return externalCLI(account)
}

// externalCLI loads credentials from the local Qwen CLI when external sign-in borrowing is allowed.
func externalCLI(account credentials.Account) (credentials.Credential, bool) {
	if !adopts(account) {
		return credentials.Credential{}, false
	}
	tokens, err := readCLI()
	if err != nil || strings.TrimSpace(tokens.Access) == "" {
		return credentials.Credential{}, false
	}
	base := ""
	if !account.Provider.Address.Set {
		base = cmp.Or(resourceBaseURL(tokens.Resource),
			alibabaconfig.Endpoint(alibabaconfig.TypeQwenOAuth, alibabaconfig.RegionIntl, account.Fields.LookupEnv))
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

// Due reports whether an OAuth account's token is expired, missing an expiry, or within the refresh window.
func (s source) Due(account credentials.Account) bool {
	credential, ok := s.Credential(account)
	if !ok || credential.Auth != provider.AuthOAuth {
		return false
	}
	return credential.Expires.IsZero() || time.Now().Add(skew).After(credential.Expires)
}

// Rotates reports whether the account stores a rotating Qwen refresh token.
func (source) Rotates(account credentials.Account) bool {
	return account.Spec() == alibabaconfig.Name && account.Name != "" && account.Fields.GetString(alibabaconfig.RefreshToken) != ""
}

// Renew refreshes a Qwen OAuth token in icebath storage or the Qwen CLI file.
func (s source) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	credential, ok := s.Credential(account)
	if account.Spec() != alibabaconfig.Name || !ok || credential.Auth != provider.AuthOAuth {
		return false, nil
	}
	if credential.Origin == credentials.External {
		unlock, err := fsx.Lock(ctx, strings.TrimSuffix(CLIPath(), ".json")+".lock", 25*time.Second)
		if err != nil {
			return true, err
		}
		defer unlock()
		cli, err := loadCLI(CLIPath())
		if err != nil {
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
	own := Tokens{Access: account.Fields.GetString(alibabaconfig.AccessToken), Refresh: account.Fields.GetString(alibabaconfig.RefreshToken),
		Resource: account.Fields.GetString(alibabaconfig.ResourceURL), Expiry: int64(account.Fields.GetInt(alibabaconfig.Expiry))}
	renewed, err := Refresh(ctx, account.Fields.Getenv, own)
	if err != nil {
		return true, err
	}
	return true, account.Rewrite(renewed.fields())
}

func (t Tokens) fields() map[string]any {
	return map[string]any{alibabaconfig.AccessToken: t.Access, alibabaconfig.RefreshToken: t.Refresh, alibabaconfig.ResourceURL: t.Resource,
		alibabaconfig.Expiry: t.Expiry}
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

// CodingPlan connects an Alibaba Cloud Coding Plan API key and region.
var CodingPlan = credentials.SignIn{Spec: alibabaconfig.Name, Title: "Coding Plan", About: "Connect with an Alibaba Cloud Coding Plan API key",
	Type: alibabaconfig.TypeCodingPlan, Run: codingPlanKey, Key: true, Attended: true}

// TokenPlan connects an Alibaba Cloud Token Plan API key and region.
var TokenPlan = credentials.SignIn{Spec: alibabaconfig.Name, Title: "Token Plan", About: "Connect with an Alibaba Cloud Token Plan API key",
	Type: alibabaconfig.TypeTokenPlan, Run: tokenPlanKey, Key: true, Attended: true}

// QwenOAuth runs the Qwen OAuth device-code flow and stores tokens in icebath.
var QwenOAuth = credentials.SignIn{Spec: alibabaconfig.Name, Title: "Qwen OAuth", About: "Sign in with your Qwen account in the browser",
	Type: alibabaconfig.TypeQwenOAuth, Run: signIn}

// QwenCLI reuses the Qwen CLI credentials of the computer icebath runs on.
var QwenCLI = credentials.SignIn{Spec: alibabaconfig.Name, Title: "Qwen CLI sign-in on the icebath computer",
	About: "Reuse the Qwen CLI sign-in of the computer icebath runs on", Type: alibabaconfig.TypeQwenCLI, Run: borrowed, Local: true}

// codingPlanKey prompts for a Coding Plan API key and region.
func codingPlanKey(p *credentials.Prompter) (credentials.Signed, error) {
	return planKey(p, alibabaconfig.TypeCodingPlan, "Coding Plan")
}

// tokenPlanKey prompts for a Token Plan API key and region.
func tokenPlanKey(p *credentials.Prompter) (credentials.Signed, error) {
	return planKey(p, alibabaconfig.TypeTokenPlan, "Token Plan")
}

// planKey prompts for a plan API key and region and signs in with the account type of that plan.
func planKey(p *credentials.Prompter, accountType, label string) (credentials.Signed, error) {
	key := p.Option("key")
	if key == "" {
		typed, ok := p.Ask(label+" API key", true)
		if !ok {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		key = strings.TrimSpace(typed)
	}
	if key == "" {
		return credentials.Signed{}, failed("No "+label+" API key was entered, so no account was added.", "no_key", nil)
	}
	region := p.Option("region")
	if region == "" {
		typed, ok := p.Ask("Region (intl or cn, blank for intl)", false)
		if !ok {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		region = typed
	}
	normalized := alibabaconfig.NormalizeRegion(region)
	return credentials.Signed{Fields: map[string]any{providerconfig.APIKeyField: key, alibabaconfig.AccountType: accountType,
		alibabaconfig.Region: normalized}}, nil
}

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
	p.Say("Waiting for you to approve the sign-in.")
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
			return credentials.Signed{}, failed("Sign-in was denied at Qwen, so nothing was saved.", "access_denied", nil)
		case poll.Status != http.StatusOK || credentials.Text(body["access_token"]) == "":
			return credentials.Signed{}, failed("Qwen rejected the sign-in: "+strings.TrimSuffix(strs.Filled(credentials.Text(body["error_description"]), code, poll.Text()), ".")+".",
				"qwen_device_token_failed", nil)
		}
		tokens := Tokens{Access: credentials.Text(body["access_token"]), Refresh: credentials.Text(body["refresh_token"]), Type: credentials.Text(body["token_type"]),
			Resource: credentials.Text(body["resource_url"])}
		if seconds, ok := config.Whole(body["expires_in"]); ok && seconds > 0 {
			tokens.Expiry = time.Now().UnixMilli() + int64(seconds)*1000
		}
		p.Say("You are signed in to Qwen.")
		return credentials.Signed{Fields: tokens.fields(), Identity: cmp.Or(credentials.Identity(tokens.Access), credentials.Identity(credentials.Text(body["id_token"])))}, nil
	}
	return credentials.Signed{}, failed("Sign-in was not approved in time.", credentials.Expired, nil)
}

// borrowed signs in with the Qwen CLI credentials of the computer icebath runs on, which must hold an access token.
func borrowed(*credentials.Prompter) (credentials.Signed, error) {
	tokens, err := readCLI()
	if err != nil {
		return credentials.Signed{}, err
	}
	if strings.TrimSpace(tokens.Access) == "" {
		return credentials.Signed{}, failed("The Qwen CLI credentials at "+CLIPath()+" on the computer icebath runs on contain no access "+
			"token. "+switchTo, "qwen_auth_missing", nil)
	}
	return credentials.Signed{Fields: map[string]any{providerconfig.Program: qwenCLI}, Identity: credentials.Identity(tokens.Access)}, nil
}

// Why explains why a Qwen CLI-backed account lacks active credentials.
func (source) Why(account credentials.Account) (string, bool) {
	if account.Spec() != alibabaconfig.Name || account.Name == "" || account.Program() != qwenCLI {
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

// SignIns returns the sign-in flows for Alibaba accounts.
func (source) SignIns() []credentials.SignIn {
	return []credentials.SignIn{CodingPlan, TokenPlan, QwenOAuth, QwenCLI}
}
