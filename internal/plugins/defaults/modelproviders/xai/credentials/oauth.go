package credentials

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	xaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// OIDC endpoints and client constants for xAI Grok CLI OAuth.
const (
	Issuer    = "https://auth.x.ai"
	discovery = Issuer + "/.well-known/openid-configuration"
	deviceURL = Issuer + "/oauth2/device/code"
	ClientID  = "b1a00492-073a-47ea-816f-4c329264a828"
	scope     = "openid profile email offline_access grok-cli:access api:access"
	grant     = "urn:ietf:params:oauth:grant-type:device_code"
	// Refresh lead times before token expiration (long-lived vs <= 45m tokens).
	longSkew  = time.Hour
	shortSkew = 2 * time.Minute
	relogin   = "Sign in to xAI again in /providers."
)

// oauth manages xAI OAuth credentials stored in user accounts.
type oauth struct{}

func (oauth) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != xaiconfig.Name || account.Name == "" {
		return credentials.Credential{}, false
	}
	token := strings.TrimSpace(account.Fields.GetString(xaiconfig.AccessToken))
	if token == "" {
		return credentials.Credential{}, false
	}
	return credentials.Credential{APIKey: token, Auth: provider.AuthOAuth, Origin: credentials.Saved, BaseURL: Inference(account.Provider, account.Fields),
		Expires: credentials.JWTExpiry(token), Identity: cmp.Or(credentials.Identity(token), credentials.Identity(account.Fields.GetString(xaiconfig.IDToken)))}, true
}

// Inference returns the xAI API base URL, falling back to OAuthBaseURL if the configured URL is not HTTPS on x.ai.
func Inference(instance provider.Instance, fields interface {
	LookupEnv(name string) (string, bool)
}) string {
	base := instance.Spec.BaseURL
	if override, _ := fields.LookupEnv(xaiconfig.IcebathBaseURLEnv); strings.TrimSpace(override) != "" {
		base = override
	}
	candidate := strings.TrimRight(strings.TrimSpace(base), "/")
	if candidate == "" {
		return xaiconfig.OAuthBaseURL
	}
	if problem := origin(candidate); problem != "" {
		log.Warn().Str("base_url", instance.Address.Put(candidate)).Str("problem", problem).
			Msg("Ignored non-x.ai or non-HTTPS base URL for xAI OAuth; using default endpoint")
		return xaiconfig.OAuthBaseURL
	}
	return candidate
}

// origin validates that raw is an HTTPS URL on x.ai, returning the reason if invalid.
func origin(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "malformed"
	}
	host := strings.ToLower(parsed.Hostname())
	switch {
	case parsed.Scheme != "https":
		return "not HTTPS"
	case host == "":
		return "no host"
	case host != "x.ai" && !strings.HasSuffix(host, ".x.ai"):
		return "not on x.ai"
	}
	return ""
}

// skew returns the pre-expiry refresh window for token.
func skew(token string) time.Duration {
	if expires := credentials.JWTExpiry(token); !expires.IsZero() {
		if left := time.Until(expires); left > 0 && left <= 45*time.Minute {
			return shortSkew
		}
	}
	return longSkew
}

func (oauth) Due(account credentials.Account) bool {
	if account.Spec() != xaiconfig.Name || account.Name == "" || account.Fields.GetString(xaiconfig.RefreshToken) == "" {
		return false
	}
	token := account.Fields.GetString(xaiconfig.AccessToken)
	expires := credentials.JWTExpiry(token)
	return !expires.IsZero() && time.Now().Add(skew(token)).After(expires)
}

// Rotates reports whether the account uses single-use xAI OAuth refresh tokens.
func (oauth) Rotates(account credentials.Account) bool {
	return account.Spec() == xaiconfig.Name && account.Name != "" && account.Fields.GetString(xaiconfig.RefreshToken) != ""
}

func (oauth) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if account.Spec() != xaiconfig.Name || account.Name == "" {
		return false, nil
	}
	refresh := strings.TrimSpace(account.Fields.GetString(xaiconfig.RefreshToken))
	if refresh == "" {
		return false, nil
	}
	wait := max(account.Provider.Settings.GetDuration(xaiconfig.RefreshTimeout), 5*time.Second)
	tokens, err := Refresh(ctx, account.Fields.Getenv, refresh, account.Fields.GetString(xaiconfig.TokenEndpoint), wait)
	if err != nil {
		return true, err
	}
	return true, account.Rewrite(tokens.fields())
}

// Tokens stores refreshed xAI OAuth credentials and token endpoint metadata.
type Tokens struct {
	Access, Refresh, ID string
	Endpoint            string
	Refreshed           string
}

func (t Tokens) fields() map[string]any {
	return map[string]any{xaiconfig.AccessToken: t.Access, xaiconfig.RefreshToken: t.Refresh, xaiconfig.IDToken: t.ID,
		xaiconfig.TokenEndpoint: t.Endpoint, xaiconfig.LastRefresh: t.Refreshed}
}

func failed(message, code string, relogin bool) *credentials.AuthError {
	return credentials.Failed(xaiconfig.Name, code, message, relogin, nil)
}

// discover fetches and validates the authorization and token endpoints from xAI OIDC discovery.
func discover(ctx context.Context, env httpx.Env, wait time.Duration) (authorize, token string, err error) {
	reply, err := credentials.Get(ctx, credentials.Client(env, wait), discovery, nil)
	if err != nil {
		failure := failed(fmt.Sprintf("Could not reach xAI sign-in service: %s.", err), "xai_discovery_failed", false)
		failure.Err = err
		return "", "", failure
	}
	if reply.Status != 200 {
		return "", "", failed(fmt.Sprintf("xAI sign-in service returned HTTP %d. Try again later.", reply.Status), "xai_discovery_failed", false)
	}
	payload, err := reply.JSON()
	if err != nil {
		return "", "", failed(fmt.Sprintf("Invalid response from xAI sign-in service: %s.", err), "xai_discovery_invalid_json", false)
	}
	authorize, token = credentials.Text(payload["authorization_endpoint"]), credentials.Text(payload["token_endpoint"])
	if authorize == "" || token == "" {
		return "", "", failed("xAI OIDC discovery response is missing endpoints. Try again later.", "xai_discovery_incomplete", false)
	}
	for field, value := range map[string]string{"authorization_endpoint": authorize, "token_endpoint": token} {
		if err := endpoint(value, field); err != nil {
			return "", "", err
		}
	}
	return authorize, token, nil
}

// endpoint rejects any OAuth endpoint that is not HTTPS on x.ai.
func endpoint(raw, field string) error {
	switch origin(raw) {
	case "":
		return nil
	case "not HTTPS":
		return failed(fmt.Sprintf("Refused insecure xAI sign-in URL: %s.", strconv.Quote(raw)), "xai_discovery_invalid", false)
	case "no host", "malformed":
		return failed(fmt.Sprintf("Refused xAI sign-in URL with missing host: %s.", strconv.Quote(raw)), "xai_discovery_invalid", false)
	}
	parsed, _ := url.Parse(raw)
	return failed(fmt.Sprintf("Refused cached sign-in host %s because it is not on x.ai. %s",
		strconv.Quote(parsed.Hostname()), relogin), "xai_discovery_invalid", false)
}

// Refresh exchanges refresh for new OAuth tokens at tokenEndpoint, discovering it if empty.
func Refresh(ctx context.Context, env httpx.Env, refresh, tokenEndpoint string, wait time.Duration) (Tokens, error) {
	if strings.TrimSpace(refresh) == "" {
		return Tokens{}, failed("Missing xAI refresh token. "+relogin, "xai_auth_missing_refresh_token", true)
	}
	if strings.TrimSpace(tokenEndpoint) == "" {
		var err error
		if _, tokenEndpoint, err = discover(ctx, env, wait); err != nil {
			return Tokens{}, err
		}
	}
	if err := endpoint(tokenEndpoint, "token_endpoint"); err != nil {
		return Tokens{}, err
	}
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {ClientID}, "refresh_token": {refresh}}
	reply, err := credentials.PostForm(ctx, credentials.Client(env, wait), tokenEndpoint, form, nil)
	if err != nil {
		return Tokens{}, err
	}
	if reply.Status != 200 {
		suffix := ""
		if detail := reply.Text(); detail != "" {
			suffix = " Details: " + strs.Sentence(detail)
		}
		if reply.Status == 403 {
			return Tokens{}, failed("xAI token refresh failed with HTTP 403."+suffix+" Your plan may not allow usage outside the Grok "+
				"app. Add an xAI API key in /providers or upgrade at https://x.ai/grok.",
				"xai_oauth_tier_denied", false)
		}
		return Tokens{}, failed("xAI token refresh failed."+suffix, "xai_refresh_failed", reply.Status == 400 || reply.Status == 401)
	}
	payload, err := reply.JSON()
	if err != nil {
		return Tokens{}, failed(fmt.Sprintf("Invalid JSON in xAI token refresh response: %s.", err), "xai_refresh_invalid_json", false)
	}
	tokens := issued(payload, refresh, tokenEndpoint)
	if tokens.Access == "" {
		return Tokens{}, failed("xAI token refresh response is missing access_token. "+relogin, "xai_refresh_missing_access_token", true)
	}
	return tokens, nil
}

// issued constructs Tokens from a token endpoint response, preserving refresh if not rotated.
func issued(payload map[string]any, refresh, tokenEndpoint string) Tokens {
	return Tokens{Access: credentials.Text(payload["access_token"]), Refresh: cmp.Or(credentials.Text(payload["refresh_token"]), strings.TrimSpace(refresh)),
		ID: credentials.Text(payload["id_token"]), Endpoint: tokenEndpoint, Refreshed: time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")}
}

// SignIn signs in to an xAI account with SuperGrok by device code.
var SignIn = credentials.SignIn{Spec: xaiconfig.Name, Title: "Grok account with SuperGrok", Type: credentials.OAuth, Run: signIn}

func signIn(p *credentials.Prompter) (credentials.Signed, error) {
	p.Say("")
	p.Say("Signing in to your Grok account with SuperGrok.")
	p.Say("This sign-in is configured for icebath.")
	wait := p.Wait(20 * time.Second)
	_, tokenEndpoint, err := discover(p.Ctx, p.Env, wait)
	if err != nil {
		return credentials.Signed{}, err
	}
	client := credentials.Client(p.Env, max(wait, 20*time.Second))
	header := map[string]string{"Accept": "application/json"}
	reply, err := credentials.PostForm(p.Ctx, client, deviceURL, url.Values{"client_id": {ClientID}, "scope": {scope}}, header)
	if err != nil {
		return credentials.Signed{}, err
	}
	if reply.Status != 200 {
		detail := ""
		if text := reply.Text(); text != "" {
			detail = " Details: " + strs.Sentence(text)
		}
		return credentials.Signed{}, failed(fmt.Sprintf("xAI device code request failed with HTTP %d.%s", reply.Status, detail),
			"device_code_request_failed", false)
	}
	device, err := reply.JSON()
	if err != nil {
		return credentials.Signed{}, err
	}
	var missing []string
	for _, key := range []string{"device_code", "user_code", "verification_uri", "verification_uri_complete", "expires_in", "interval"} {
		if _, ok := device[key]; !ok {
			missing = append(missing, key)
		}
	}
	if len(missing) > 0 {
		return credentials.Signed{}, failed("xAI device code response is missing "+strings.Join(missing, ", ")+". Restart sign-in.",
			"device_code_invalid", false)
	}
	interval, ok := config.Whole(device["interval"])
	if !ok {
		return credentials.Signed{}, fmt.Errorf("Invalid polling interval %v in xAI device code response.", device["interval"])
	}
	expires, ok := config.Whole(device["expires_in"])
	if !ok {
		return credentials.Signed{}, fmt.Errorf("Invalid expiration %v in xAI device code response.", device["expires_in"])
	}
	p.Instructions(cmp.Or(credentials.Text(device["verification_uri_complete"]), credentials.Text(device["verification_uri"])), credentials.Text(device["user_code"]))
	p.Pending("Waiting for you to approve the sign-in.")
	code := credentials.Text(device["device_code"])
	payload, err := credentials.Poll{
		Provider: xaiconfig.Name,
		Post: func() (*credentials.Reply, error) {
			return credentials.PostForm(p.Ctx, client, tokenEndpoint, url.Values{"grant_type": {grant}, "client_id": {ClientID}, "device_code": {code}}, header)
		},
		Expires:  time.Duration(expires) * time.Second,
		Interval: time.Duration(max(1, interval)) * time.Second,
		Granted: func(payload map[string]any) error {
			for _, name := range []string{"access_token", "refresh_token"} {
				if credentials.Text(payload[name]) == "" {
					return failed(fmt.Sprintf("xAI sign-in response is missing %s. Restart sign-in.", name),
						"xai_device_token_invalid", false)
				}
			}
			return nil
		},
	}.Run(p.Ctx)
	if err != nil {
		return credentials.Signed{}, err
	}
	tokens := issued(payload, "", tokenEndpoint)
	return credentials.Signed{Fields: tokens.fields(), Identity: cmp.Or(credentials.Identity(tokens.Access), credentials.Identity(tokens.ID))}, nil
}

// SignIns returns the sign-in flows for xAI accounts.
func (oauth) SignIns() []credentials.SignIn {
	return []credentials.SignIn{SignIn}
}
