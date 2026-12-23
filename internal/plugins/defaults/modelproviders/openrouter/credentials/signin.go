package credentials

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	openrouterconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	authorize = "https://openrouter.ai/auth"
	keys      = "https://openrouter.ai/api/v1/auth/keys"
	keyInfo   = "https://openrouter.ai/api/v1/key"
	docs      = "https://openrouter.ai/docs/guides/overview/auth/oauth"
)

// SignIn runs the OpenRouter OAuth PKCE flow: the browser comes back to a loopback listener when it can, and OpenRouter shows a code to
// paste when it cannot.
var SignIn = credentials.SignIn{Spec: openrouterconfig.Name, Title: "OpenRouter account", Type: credentials.OAuth, Run: signIn, Loopback: true,
	Attended: true}

func failed(message, code string, relogin bool) *credentials.AuthError {
	return credentials.Failed(openrouterconfig.Name, code, message, relogin, nil)
}

func signIn(p *credentials.Prompter) (credentials.Signed, error) {
	verifier, challenge := credentials.PKCE(64)
	params := url.Values{"code_challenge": {challenge}, "code_challenge_method": {"S256"}}
	var code string
	if !p.Browsing() {
		params.Set("key_label", "icebath-agent")
		link := authorize + "?" + params.Encode()
		p.Say("OpenRouter shows an authorization code at the end of this sign-in.")
		p.Say("Open the link in any browser, authorize icebath, and paste the code OpenRouter shows.")
		p.Instructions(link, "")
		typed, ok := p.Ask("Code", true)
		if !ok {
			return credentials.Signed{}, credentials.ErrCancelled
		}
		if code = strings.TrimSpace(typed); code == "" {
			return credentials.Signed{}, failed("No authorization code was entered, so the sign-in stopped.", "openrouter_auth_no_code", false)
		}
	} else {
		state := strs.Token(32)
		callback, err := p.Listen("127.0.0.1", 0, "/callback/"+strs.Token(16), "OpenRouter", "openrouter_callback_bind_failed")
		if err != nil {
			return credentials.Signed{}, err
		}
		defer callback.Close()
		params.Set("callback_url", callback.Redirect)
		params.Set("state", state)
		link := authorize + "?" + params.Encode()
		p.Say("Authorize icebath with OpenRouter in your browser. How this works: %s", docs)
		p.Instructions(link, "")
		p.Say("Waiting for the browser to come back from OpenRouter.")
		if code, err = callback.Wait(p.Ctx, p.Wait(300*time.Second), state, openrouterconfig.Name); err != nil {
			return credentials.Signed{}, err
		}
	}
	p.Say("Exchanging authorization code for an OpenRouter API key.")
	reply, err := credentials.PostJSON(p.Ctx, credentials.Client(p.Env, 20*time.Second), keys, map[string]string{"code": code, "code_verifier": verifier,
		"code_challenge_method": "S256"}, nil)
	if err != nil {
		failure := failed(fmt.Sprintf("Failed to reach OpenRouter to complete sign-in: %s.", err), "openrouter_token_exchange_failed", false)
		failure.Err = err
		return credentials.Signed{}, failure
	}
	switch {
	case reply.Status == 403:
		return credentials.Signed{}, failed("OpenRouter rejected the authorization code (invalid, already used, or older than 10 minutes). Start the sign-in again.",
			"openrouter_token_exchange_denied", true)
	case reply.Status >= 400:
		suffix := ""
		if detail := reply.Text(); detail != "" {
			suffix = " OpenRouter returned: " + strs.Sentence(detail)
		}
		return credentials.Signed{}, failed(fmt.Sprintf("OpenRouter rejected the token exchange (HTTP %d).%s", reply.Status, suffix),
			"openrouter_token_exchange_failed", false)
	}
	payload, err := reply.JSON()
	if err != nil {
		return credentials.Signed{}, failed("Could not parse OpenRouter's sign-in response. Start the sign-in again.", "openrouter_token_exchange_invalid", false)
	}
	key := credentials.Text(payload["key"])
	if key == "" {
		return credentials.Signed{}, failed("OpenRouter's sign-in response did not include an API key. Start the sign-in again.", "openrouter_token_exchange_invalid", false)
	}
	identity := cmp.Or(credentials.Text(payload["email"]), credentials.Text(payload["name"]), credentials.Text(payload["user_id"]),
		keyIdentity(p.Ctx, p.Env, key), "OpenRouter")
	return credentials.Signed{Fields: map[string]any{providerconfig.APIKeyField: key}, Identity: identity}, nil
}

// keyIdentity reads a non-secret label or account name for the newly minted OpenRouter key on a best-effort basis.
func keyIdentity(ctx context.Context, env httpx.Env, key string) string {
	if ctx == nil {
		ctx = context.Background()
	}
	capped, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	reply, err := credentials.Get(capped, credentials.Client(env, 10*time.Second), keyInfo, map[string]string{
		"Authorization": "Bearer " + key,
		"Accept":        "application/json",
	})
	if err != nil || reply.Status < 200 || reply.Status >= 300 {
		return ""
	}
	payload, err := reply.JSON()
	if err != nil {
		return ""
	}
	data, _ := payload["data"].(map[string]any)
	label := credentials.Text(data["label"])
	if label != "" && label == key {
		label = ""
	}
	return cmp.Or(credentials.Text(data["email"]), credentials.Text(data["name"]), label)
}
