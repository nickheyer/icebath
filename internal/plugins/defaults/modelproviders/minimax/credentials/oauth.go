package credentials

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	minimaxconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/minimax/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	grant = "urn:ietf:params:oauth:grant-type:user_code"
	// How long before its expiry a MiniMax token is renewed
	skew = time.Minute
)

// MiniMax sign-ins kept in accounts
type oauth struct{}

func (oauth) Credential(account credentials.Account) (credentials.Credential, bool) {
	if account.Spec() != minimaxconfig.OAuthName || account.Name == "" {
		return credentials.Credential{}, false
	}
	token := strings.TrimSpace(account.Fields.GetString(minimaxconfig.AccessToken))
	if token == "" {
		return credentials.Credential{}, false
	}
	base := strings.TrimRight(account.Fields.GetString(minimaxconfig.Endpoint), "/")
	credential := credentials.Credential{APIKey: token, Auth: provider.AuthOAuth, Origin: credentials.Saved, BaseURL: base,
		Address:  provider.Written{As: strings.TrimRight(account.Fields.WrittenString(minimaxconfig.Endpoint), "/"), Read: base, Set: account.Fields.Configured(minimaxconfig.Endpoint)},
		Identity: credentials.Identity(token)}
	if ms := int64(account.Fields.GetInt(minimaxconfig.Expiry)); ms > 0 {
		credential.Expires = time.UnixMilli(ms)
	}
	return credential, true
}

func (o oauth) Due(account credentials.Account) bool {
	credential, ok := o.Credential(account)
	return ok && account.Fields.GetString(minimaxconfig.RefreshToken) != "" && !credential.Expires.IsZero() && time.Now().Add(skew).After(credential.Expires)
}

// Whether the account holds a MiniMax sign-in whose refresh token rotates, so another profile can't share a copy of it
func (oauth) Rotates(account credentials.Account) bool {
	return account.Spec() == minimaxconfig.OAuthName && account.Name != "" && account.Fields.GetString(minimaxconfig.RefreshToken) != ""
}

// Renews the sign-in at the portal and with the client it was made with
func (oauth) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	if account.Spec() != minimaxconfig.OAuthName || account.Name == "" {
		return false, nil
	}
	refresh := account.Fields.GetString(minimaxconfig.RefreshToken)
	if refresh == "" {
		return true, failed("This MiniMax sign-in keeps no way to renew itself. Sign in again.", "no_refresh_token", true)
	}
	portal := strs.Filled(account.Fields.GetString(minimaxconfig.Portal), minimaxconfig.OAuthPortal)
	client := strs.Filled(account.Fields.GetString(minimaxconfig.Client), minimaxconfig.OAuthClientID)
	reply, err := credentials.PostForm(ctx, credentials.Client(account.Fields.Getenv, 20*time.Second), portal+"/oauth/token",
		url.Values{"grant_type": {"refresh_token"}, "client_id": {client}, "refresh_token": {refresh}}, map[string]string{"Accept": "application/json"})
	if err != nil {
		return true, err
	}
	if reply.Status != 200 {
		body := strs.Filled(reply.Text(), fmt.Sprintf("HTTP status %d", reply.Status))
		lower := strings.ToLower(body)
		relogin := strings.Contains(lower, "invalid_grant") || strings.Contains(lower, "refresh_token_reused") || strings.Contains(lower, "invalid_refresh_token")
		return true, failed("MiniMax refused to renew the sign-in: "+strs.Sentence(body), "refresh_failed", relogin)
	}
	payload, err := reply.JSON()
	if err != nil {
		return true, err
	}
	if payload["status"] != "success" {
		return true, failed("MiniMax did not renew the sign-in. Sign in again.", "refresh_failed", true)
	}
	access := credentials.Text(payload["access_token"])
	if access == "" {
		return true, failed("MiniMax renewed the sign-in without sending a new token. Sign in again.", "refresh_missing_access_token", true)
	}
	expires, err := expiry(payload["expired_in"])
	if err != nil {
		return true, err
	}
	return true, account.Rewrite(map[string]any{minimaxconfig.AccessToken: access,
		minimaxconfig.RefreshToken: strs.Filled(credentials.Text(payload["refresh_token"]), refresh), minimaxconfig.Expiry: expires.UnixMilli()})
}

func failed(message, code string, relogin bool) *credentials.AuthError {
	return credentials.Failed(minimaxconfig.OAuthName, code, message, relogin, nil)
}

// When a token expires from expired_in, which MiniMax gives as Unix milliseconds or as a lifetime in seconds
func expiry(value any) (time.Time, error) {
	n, ok := config.Whole(value)
	if !ok {
		return time.Time{}, fmt.Errorf("MiniMax gave a sign-in that can't be used, because its lifetime %v is not a whole number.", value)
	}
	now := time.Now()
	if int64(n) > now.UnixMilli()/2 {
		return time.UnixMilli(int64(n)), nil
	}
	return now.Add(time.Duration(max(1, n)) * time.Second), nil
}

// Sign-ins at MiniMax's global and China portals, by a code typed on the portal's page
var (
	SignIn   = credentials.SignIn{Spec: minimaxconfig.OAuthName, Title: "MiniMax account", Type: credentials.OAuth, Run: signIn}
	SignInCN = credentials.SignIn{Spec: minimaxconfig.OAuthName, Title: "MiniMax account in China", Type: "oauth-cn",
		Run: func(p *credentials.Prompter) (credentials.Signed, error) {
			if p.Options == nil {
				p.Options = map[string]string{}
			}
			p.Options["region"] = "cn"
			return signIn(p)
		}}
)

func signIn(p *credentials.Prompter) (credentials.Signed, error) {
	region := strs.Filled(p.Option("region"), "global")
	portal, inference, where := minimaxconfig.OAuthPortal, minimaxconfig.OAuthBaseURL, "outside China"
	if region == "cn" {
		portal, inference, where = minimaxconfig.OAuthCNPortal, minimaxconfig.OAuthCNBaseURL, "in China"
	}
	verifier, challenge := credentials.PKCE(64)
	if len(verifier) > 96 {
		verifier = verifier[:96]
	}
	state := strs.Token(16)
	p.Say("Signing in to your MiniMax account %s.", where)
	p.Say("MiniMax sign-in page: %s", portal)
	client := credentials.Client(p.Env, p.Wait(15*time.Second))
	header := map[string]string{"x-request-id": uuid.NewString(), "Accept": "application/json"}
	reply, err := credentials.PostForm(p.Ctx, client, portal+"/oauth/code", url.Values{"response_type": {"code"}, "client_id": {minimaxconfig.OAuthClientID},
		"scope": {minimaxconfig.OAuthScope}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}, "state": {state}}, header)
	if err != nil {
		return credentials.Signed{}, err
	}
	if reply.Status != 200 {
		return credentials.Signed{}, failed("MiniMax refused to start the sign-in: "+strings.TrimSuffix(strs.Filled(reply.Text(),
			fmt.Sprintf("HTTP status %d", reply.Status)), ".")+".", "authorization_failed", false)
	}
	var code map[string]any
	if err := json.Unmarshal(reply.Body, &code); err != nil {
		return credentials.Signed{}, err
	}
	for _, field := range []string{"user_code", "verification_uri", "expired_in"} {
		if _, ok := code[field]; !ok {
			return credentials.Signed{}, failed("MiniMax started the sign-in without sending "+field+". Start the sign-in again.", "authorization_incomplete", false)
		}
	}
	if got, _ := code["state"].(string); got != state {
		return credentials.Signed{}, failed("MiniMax's answer did not come from this sign-in, so it was refused. Start the sign-in again.", "state_mismatch", false)
	}
	p.Instructions(credentials.Text(code["verification_uri"]), credentials.Text(code["user_code"]))
	interval := 2 * time.Second
	if raw, ok := code["interval"]; ok && raw != nil {
		ms, ok := config.Whole(raw)
		if !ok {
			return credentials.Signed{}, fmt.Errorf("MiniMax gave a sign-in code that can't be used, because %v is not a whole number.", raw)
		}
		interval = max(2*time.Second, time.Duration(ms)*time.Millisecond)
	}
	deadline, err := expiry(code["expired_in"])
	if err != nil {
		return credentials.Signed{}, err
	}
	p.Pending("Waiting for you to approve the sign-in.")
	failures := 0
	backoff := time.Duration(0)
	for time.Now().Before(deadline) {
		wait := max(interval, backoff)
		if err := credentials.Sleep(p.Ctx, min(wait, time.Until(deadline))); err != nil {
			return credentials.Signed{}, err
		}
		if !time.Now().Before(deadline) {
			break
		}
		poll, err := credentials.PostForm(p.Ctx, client, portal+"/oauth/token", url.Values{"grant_type": {grant}, "client_id": {minimaxconfig.OAuthClientID},
			"user_code": {credentials.Text(code["user_code"])}, "code_verifier": {verifier}}, map[string]string{"Accept": "application/json"})
		if err != nil {
			if p.Ctx.Err() != nil {
				return credentials.Signed{}, errors.Join(credentials.ErrCancelled, p.Ctx.Err())
			}
			failures++
			if failures >= 5 {
				return credentials.Signed{}, err
			}
			backoff = min(max(backoff*2, interval*2, 5*time.Second), time.Minute)
			continue
		}
		payload, jsonErr := poll.JSON()
		if poll.Status == http.StatusRequestTimeout || poll.Status == http.StatusTooManyRequests || poll.Status >= 500 {
			if jsonErr == nil && credentials.Text(payload["error"]) == "slow_down" {
				interval = min(interval+5*time.Second, 30*time.Second)
				if asked, ok := config.Whole(payload["interval"]); ok && asked > 0 {
					interval = max(interval, time.Duration(asked)*time.Second)
				}
				failures, backoff = 0, 0
				continue
			}
			failures++
			if after, ok := poll.RetryAfter(); ok {
				backoff = min(max(interval, after), time.Minute)
			} else {
				backoff = min(max(backoff*2, interval*2, 5*time.Second), time.Minute)
			}
			continue
		}
		failures, backoff = 0, 0
		if poll.Status != http.StatusOK {
			if jsonErr == nil {
				switch credentials.Text(payload["error"]) {
				case "authorization_pending":
					continue
				case "slow_down":
					interval = min(interval+5*time.Second, 30*time.Second)
					if asked, ok := config.Whole(payload["interval"]); ok && asked > 0 {
						interval = max(interval, time.Duration(asked)*time.Second)
					}
					continue
				case "expired_token":
					return credentials.Signed{}, failed("The sign-in was not approved in time.", credentials.Expired, false)
				case "access_denied":
					return credentials.Signed{}, failed("MiniMax turned the sign-in down. Try again later.", "authorization_denied", false)
				}
			}
			message := poll.Text()
			var refused struct {
				Base struct {
					Message string `json:"status_msg"`
				} `json:"base_resp"`
			}
			if json.Unmarshal(poll.Body, &refused) == nil && refused.Base.Message != "" {
				message = refused.Base.Message
			}
			return credentials.Signed{}, failed("MiniMax ended the sign-in. It said: "+strs.Sentence(strs.Filled(message, "nothing more")),
				"token_exchange_failed", false)
		}
		if jsonErr != nil {
			failures++
			if failures >= 5 {
				return credentials.Signed{}, failed("MiniMax's answer could not be read. Start the sign-in again.", "token_exchange_failed", false)
			}
			backoff = min(max(backoff*2, interval*2, 5*time.Second), time.Minute)
			continue
		}
		if credentials.Text(payload["error"]) == "slow_down" || payload["status"] == "slow_down" {
			interval = min(interval+5*time.Second, 30*time.Second)
			continue
		}
		switch payload["status"] {
		case "error":
			return credentials.Signed{}, failed("MiniMax turned the sign-in down. Try again later.", "authorization_denied", false)
		case "success":
			for _, field := range []string{"access_token", "refresh_token", "expired_in"} {
				if payload[field] == nil || payload[field] == "" {
					return credentials.Signed{}, failed("MiniMax approved the sign-in without sending its tokens. Start the sign-in again.", "token_incomplete", false)
				}
			}
			expires, err := expiry(payload["expired_in"])
			if err != nil {
				return credentials.Signed{}, err
			}
			p.Say("✓ You are signed in to MiniMax.")
			if note := credentials.Text(payload["notification_message"]); note != "" {
				p.Say("MiniMax says: %s", note)
			}
			return credentials.Signed{Fields: map[string]any{minimaxconfig.AccessToken: credentials.Text(payload["access_token"]),
				minimaxconfig.RefreshToken: credentials.Text(payload["refresh_token"]), minimaxconfig.Expiry: expires.UnixMilli(),
				minimaxconfig.Portal: portal, minimaxconfig.Client: minimaxconfig.OAuthClientID, minimaxconfig.Region: region,
				minimaxconfig.Endpoint: inference}, Identity: credentials.Identity(credentials.Text(payload["access_token"]))}, nil
		}
	}
	return credentials.Signed{}, failed("The sign-in was not approved in time.", credentials.Expired, false)
}
