package credentials

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	openaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	browserScope = "openid profile email offline_access"
	callbackPort = 1455
	callbackPath = "/auth/callback"
	callbackWait = 300 * time.Second
	portBusy     = "codex_browser_port_busy"
	deviceWait   = 15 * time.Minute
	blips        = 6
)

// SignIn runs the ChatGPT OAuth flow (device code or browser) for the unified openai provider. OpenAI ends an account's older session when
// the same account signs in again, so the sign-in is exclusive.
var SignIn = credentials.SignIn{Spec: openaiconfig.Name, Title: "ChatGPT account", Type: credentials.OAuth, Run: signIn, Exclusive: true,
	Browser: fmt.Sprintf("the browser comes back to http://localhost:%d%s, and the sign-in falls back to the device code when that port "+
		"is busy. The setting providers.<name>.%s does the same.", callbackPort, callbackPath, openaiconfig.LoginFlow)}

func settingString(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var decoded string
	if yaml.Unmarshal([]byte(raw), &decoded) == nil {
		return strings.TrimSpace(decoded)
	}
	return raw
}

func signIn(p *credentials.Prompter) (credentials.Signed, error) {
	var tokens Tokens
	var err error
	if p.Option("browser") == "true" || strings.EqualFold(settingString(p.Settings[openaiconfig.LoginFlow]), openaiconfig.Browser) {
		tokens, err = browser(p)
		if failure, ok := errors.AsType[*credentials.AuthError](err); ok && failure.Code == portBusy {
			p.Say("Port %d is busy, perhaps with a Codex CLI sign-in, and OpenAI sends the browser back only to that port. Signing in with a code "+
				"instead.\n", callbackPort)
			tokens, err = device(p)
		}
	} else {
		p.Say("Signing in to your ChatGPT account.")
		p.Say("This sign-in is icebath's own and doesn't affect Codex CLI or VS Code.\n")
		tokens, err = device(p)
	}
	if err != nil {
		return credentials.Signed{}, err
	}
	return credentials.Signed{Identity: cmp.Or(Identity(tokens.ID), Identity(tokens.Access)), Fields: map[string]any{openaiconfig.AccessToken: tokens.Access,
		openaiconfig.RefreshToken: tokens.Refresh, openaiconfig.LastRefresh: tokens.Refreshed}}, nil
}

func device(p *credentials.Prompter) (Tokens, error) {
	ctx := p.Ctx
	code, err := deviceCode(p)
	if err != nil {
		return Tokens{}, err
	}
	link := Issuer + "/codex/device"
	p.Instructions(link, code.user)
	p.Pending("Waiting for you to approve the sign-in.")
	granted, err := poll(p, code)
	if err != nil {
		return Tokens{}, err
	}
	verifier := credentials.Text(granted["code_verifier"])
	authorization := credentials.Text(granted["authorization_code"])
	if authorization == "" || verifier == "" {
		return Tokens{}, failed("OpenAI approved the sign-in but sent back too little to finish it. Start the sign-in again.", "device_code_incomplete_exchange", false)
	}
	return exchange(ctx, p.Env, url.Values{"grant_type": {"authorization_code"}, "code": {authorization}, "redirect_uri": {Issuer + "/deviceauth/callback"},
		"client_id": {ClientID}, "code_verifier": {verifier}})
}

type issued struct {
	user, id string
	interval time.Duration
}

func deviceCode(p *credentials.Prompter) (issued, error) {
	var reply *credentials.Reply
	var err error
	for attempt := 1; attempt <= 4; attempt++ {
		if reply, err = post(p.Ctx, p.Env, Issuer+"/api/accounts/deviceauth/usercode", map[string]string{"client_id": ClientID}, "icebath could not ask OpenAI for a sign-in code.", "device_code_request_failed"); err != nil {
			return issued{}, err
		}
		if reply.Status != 429 || attempt == 4 {
			break
		}
		delay := time.Duration(1<<attempt) * time.Second
		if wait, ok := reply.RetryAfter(); ok {
			delay = wait
		}
		delay = min(max(delay, time.Second), time.Minute)
		p.Say("OpenAI is limiting sign-in requests. Trying again in %s.", strs.About(delay))
		if err := credentials.Sleep(p.Ctx, delay); err != nil {
			return issued{}, err
		}
	}
	switch {
	case reply.Status == 429:
		return issued{}, throttled(reply, "")
	case reply.Status != 200:
		return issued{}, failed(fmt.Sprintf("OpenAI refused to hand out a sign-in code, with HTTP status %d. Try again later.", reply.Status),
			"device_code_request_error", false)
	}
	payload, err := reply.JSON()
	if err != nil {
		return issued{}, err
	}
	interval, ok := config.Whole(payload["interval"])
	if !ok {
		interval = 5
	}
	code := issued{user: credentials.Text(payload["user_code"]), id: credentials.Text(payload["device_auth_id"]), interval: time.Duration(max(interval, 3)) * time.Second}
	if code.user == "" || code.id == "" {
		return issued{}, failed("OpenAI's sign-in code came back incomplete. Start the sign-in again.", "device_code_incomplete", false)
	}
	return code, nil
}

func poll(p *credentials.Prompter, code issued) (map[string]any, error) {
	start := time.Now()
	client, compact := credentials.Client(p.Env, 15*time.Second), false
	body := map[string]string{"device_auth_id": code.id, "user_code": code.user}
	failures := 0
	for time.Since(start) < deviceWait {
		if err := credentials.Sleep(p.Ctx, code.interval); err != nil {
			return nil, err
		}
		reply, unset, err := unsent(p.Ctx, func(ctx context.Context) (*credentials.Reply, error) {
			return credentials.PostJSON(ctx, client, Issuer+"/api/accounts/deviceauth/token", body, nil)
		})
		if err != nil {
			if p.Ctx.Err() != nil {
				return nil, errors.Join(credentials.ErrCancelled, p.Ctx.Err())
			}
			if unset && handshake(err) && !compact {
				client, compact = credentials.Compact(p.Env, 15*time.Second), true
				continue
			}
			if failures++; !transient(err) || failures >= blips {
				message := fmt.Sprintf("The connection to OpenAI failed while waiting for your approval: %v.%s", err, hint(err, compact))
				if failures >= blips {
					message = fmt.Sprintf("The connection to OpenAI failed %d times in a row while waiting for your approval: %v.%s", failures, err,
						hint(err, compact))
				}
				return nil, credentials.Failed(openaiconfig.Name, "device_code_poll_error", message, false, err)
			}
			p.Say("The connection to OpenAI dropped for a moment. Trying again.")
			continue
		}
		failures = 0
		switch reply.Status {
		case 200:
			return reply.JSON()
		case 403, 404:
			continue
		}
		return nil, failed(fmt.Sprintf("OpenAI answered with HTTP status %d while waiting for your approval. Start the sign-in again.", reply.Status),
			"device_code_poll_error", false)
	}
	return nil, failed("The sign-in was not approved within "+strs.Span(deviceWait)+".", credentials.Expired, false)
}

func exchange(ctx context.Context, env httpx.Env, form url.Values) (Tokens, error) {
	reply, err := postForm(ctx, env, form)
	if err != nil {
		return Tokens{}, err
	}
	switch {
	case reply.Status == 429:
		return Tokens{}, throttled(reply, " while finishing the sign-in")
	case reply.Status != 200:
		return Tokens{}, failed(fmt.Sprintf("OpenAI refused to finish the sign-in, with HTTP status %d. Start the sign-in again.", reply.Status),
			"token_exchange_error", false)
	}
	payload, err := reply.JSON()
	if err != nil {
		return Tokens{}, err
	}
	tokens := Tokens{Access: credentials.Text(payload["access_token"]), Refresh: credentials.Text(payload["refresh_token"]),
		ID: credentials.Text(payload["id_token"]), Refreshed: time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")}
	if tokens.Access == "" {
		return Tokens{}, failed("OpenAI finished the sign-in without sending a token. Start the sign-in again.", "token_exchange_no_access_token", false)
	}
	return tokens, nil
}

func browser(p *credentials.Prompter) (Tokens, error) {
	verifier, challenge := credentials.PKCE(64)
	state := strs.Token(32)
	callback, err := credentials.Listen("127.0.0.1", callbackPort, callbackPath, "ChatGPT", portBusy)
	if err != nil {
		return Tokens{}, err
	}
	defer callback.Close()
	query := url.Values{"response_type": {"code"}, "client_id": {ClientID}, "redirect_uri": {callback.Redirect}, "scope": {browserScope},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "id_token_add_organizations": {"true"}, "state": {state}}
	link := Authorize + "?" + query.Encode()
	p.Say("\nSigning in to your ChatGPT account in the browser.")
	p.Say("This sign-in is icebath's own and doesn't affect Codex CLI or VS Code.\n")
	p.Say("Open this address in your browser to allow icebath: %s\n", link)
	if p.Show != nil {
		p.Show(link, "")
	}
	p.Tunnel(callback.Redirect)
	p.OpenBrowser(link, "The address is open in your browser.", "Your browser could not be opened, so open the address yourself.")
	wait := p.Wait(callbackWait)
	p.Pending(fmt.Sprintf("Waiting up to %s for your browser to come back to %s.", strs.Span(wait), callback.Redirect))
	code, err := callback.Wait(p.Ctx, wait, state, openaiconfig.Name)
	if err != nil {
		return Tokens{}, err
	}
	p.Say("Finishing the sign-in with OpenAI.")
	return exchange(p.Ctx, p.Env, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {callback.Redirect}, "client_id": {ClientID},
		"code_verifier": {verifier}})
}

func post(ctx context.Context, env httpx.Env, endpoint string, body any, what, code string) (*credentials.Reply, error) {
	return retried(ctx, env, what, code, func(ctx context.Context, client *http.Client) (*credentials.Reply, error) {
		return credentials.PostJSON(ctx, client, endpoint, body, nil)
	})
}

func postForm(ctx context.Context, env httpx.Env, form url.Values) (*credentials.Reply, error) {
	return retried(ctx, env, "icebath could not finish the sign-in with OpenAI.", "token_exchange_failed",
		func(ctx context.Context, client *http.Client) (*credentials.Reply, error) {
			return credentials.PostForm(ctx, client, TokenURL, form, nil)
		})
}

func retried(ctx context.Context, env httpx.Env, what, code string, send func(ctx context.Context, client *http.Client) (*credentials.Reply, error)) (
	*credentials.Reply, error) {
	client, compact := credentials.Client(env, 15*time.Second), false
	for attempt := 1; ; attempt++ {
		reply, unset, err := unsent(ctx, func(ctx context.Context) (*credentials.Reply, error) { return send(ctx, client) })
		if err == nil {
			return reply, nil
		}
		if ctx.Err() != nil {
			return nil, errors.Join(credentials.ErrCancelled, ctx.Err())
		}
		if unset && handshake(err) && !compact && attempt < 3 {
			client, compact = credentials.Compact(env, 15*time.Second), true
			continue
		}
		if attempt == 3 || !transient(err) {
			return nil, credentials.Failed(openaiconfig.Name, code, fmt.Sprintf("%s The connection failed: %v.%s", what, err, hint(err, compact)), false,
				err)
		}
		if err := credentials.Sleep(ctx, time.Duration(attempt)*time.Second); err != nil {
			return nil, err
		}
	}
}

func throttled(reply *credentials.Reply, during string) error {
	wait := " Wait a minute, then sign in again."
	if after, ok := reply.RetryAfter(); ok {
		wait = " Try again in about " + strs.About(after) + "."
	}
	return failed(fmt.Sprintf("OpenAI is limiting sign-in requests at the moment%s, which is not a problem with your account.%s", during, wait), RateLimited, false)
}

func transient(err error) bool {
	if _, ok := errors.AsType[*credentials.AuthError](err); ok {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	_, errno := errors.AsType[syscall.Errno](err)
	_, record := errors.AsType[tls.RecordHeaderError](err)
	_, alert := errors.AsType[tls.AlertError](err)
	return errno || record || alert
}

func unsent(ctx context.Context, send func(ctx context.Context) (*credentials.Reply, error)) (*credentials.Reply, bool, error) {
	var set atomic.Bool
	traced := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
		set.Store(err == nil)
	}})
	reply, err := send(traced)
	return reply, err != nil && !set.Load(), err
}

func certificate(err error) bool {
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return true
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return true
	}
	return strings.Contains(err.Error(), "x509:")
}

func handshake(err error) bool {
	if certificate(err) {
		return false
	}
	if _, ok := errors.AsType[tls.RecordHeaderError](err); ok || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return strings.Contains(err.Error(), "tls:") || strings.Contains(err.Error(), "handshake failure")
}

func hint(err error, compact bool) string {
	switch {
	case certificate(err):
		return " OpenAI's server certificate could not be checked, which happens behind a proxy or firewall that opens secure connections. " +
			"Have this computer trust that proxy's certificate, then sign in again in /providers."
	case handshake(err) && compact:
		return " Your network refused the secure connection, even with the smaller setup icebath tried next. Check the proxy or firewall in " +
			"between, then sign in again in /providers."
	case handshake(err):
		return " Your network refused the secure connection setup. Check the proxy or firewall in between, then sign in again in /providers."
	}
	return ""
}
