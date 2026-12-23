// Package codeassist implements shared Google OAuth sign-in, Code Assist project onboarding,
// external credential importing, and quota reporting for Code Assist providers.
package codeassist

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Default Google OAuth endpoints.
const (
	AuthorizeURL = "https://accounts.google.com/o/oauth2/v2/auth"
	TokenURL     = "https://oauth2.googleapis.com/token"
	UserinfoURL  = "https://www.googleapis.com/oauth2/v2/userinfo"
)

// Overridable OAuth endpoints used during sign-in and testing.
var authorizeURL, tokenURL, userinfoURL = AuthorizeURL, TokenURL, UserinfoURL

// Supported OAuth sign-in flow modes.
const (
	// Send the browser to the link and wait for its return to a loopback listener when it can come back there, else paste the redirect.
	FlowAuto = "auto"
	// Send the browser to the link and listen for its return on a loopback callback.
	FlowBrowser = "browser"
	// Open the authorization URL manually and paste back the resulting code or redirect URL.
	FlowPaste = "paste"
)

// Maximum time to wait for browser callback completion.
const signinWait = 5 * time.Minute

// Client configures a Google OAuth installed-application client.
type Client struct {
	// Provider spec name and external program name used in user-facing messages.
	Spec, Program string
	ID, Secret    string
	Scopes        []string
	// Loopback redirect settings; Port 0 selects any available ephemeral port.
	Host string
	Port int
	Path string
	// Redirect URL that displays an authorization code for manual copy-paste; empty uses the loopback redirect URL.
	CodePage string
	// Request prompt=consent on each sign-in so Google returns a refresh token.
	Consent bool
	// Use HTTP/1.1 without ALPN and send only explicit headers.
	Plain bool
	// Headers sent for token exchange, refresh and user-info requests. Fixed values override dynamic ones.
	Headers        map[string]string
	RequestHeaders RequestHeaders
}

// Tokens contains OAuth credentials returned from sign-in or token refresh.
type Tokens struct {
	Access, Refresh, ID string
	// Space-separated OAuth scopes granted by Google.
	Scope string
	// Access token expiration time.
	Expiry time.Time
	// Google account email address, if available.
	Email string
}

func (c Client) failed(code, message string, relogin bool, cause error) *credentials.AuthError {
	return credentials.Failed(c.Spec, code, message, relogin, cause)
}

// SignIn runs the Google OAuth PKCE flow and retrieves the authenticated account's tokens and email.
func SignIn(p *credentials.Prompter, c Client, flow string) (Tokens, error) {
	if flow == "" || flow == FlowAuto {
		flow = FlowPaste
		if p.Browsing() {
			flow = FlowBrowser
		}
	}
	verifier, challenge := credentials.PKCE(96)
	state := strs.Random(32)
	query := url.Values{"response_type": {"code"}, "client_id": {c.ID}, "scope": {strings.Join(c.Scopes, " ")}, "access_type": {"offline"},
		"state": {state}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}}
	if c.Consent {
		query.Set("prompt", "consent")
	}
	var code, redirect string
	var err error
	switch {
	case flow == FlowBrowser:
		code, redirect, err = browser(p, c, query, state)
	case c.CodePage != "":
		code, redirect, err = pasteCode(p, c, query)
	default:
		code, redirect, err = pasteAddress(p, c, query, state)
	}
	if err != nil {
		return Tokens{}, err
	}
	p.Say("Completing sign-in with Google.")
	return Exchange(p.Ctx, p.Env, c, code, redirect, verifier)
}

// redirect builds the loopback redirect URL for the given port.
func (c Client) redirect(port int) string {
	return "http://" + net.JoinHostPort(cmp.Or(c.Host, "127.0.0.1"), strconv.Itoa(port)) + c.Path
}

// browser performs OAuth sign-in in the user's browser, which comes back to a temporary loopback HTTP server.
func browser(p *credentials.Prompter, c Client, query url.Values, state string) (string, string, error) {
	busy := c.Spec + "_port_busy"
	callback, err := p.Listen("127.0.0.1", c.Port, c.Path, "your Google account", busy)
	if err != nil {
		return "", "", err
	}
	defer callback.Close()
	parsed, err := url.Parse(callback.Redirect)
	if err != nil {
		return "", "", err
	}
	port, _ := strconv.Atoi(parsed.Port())
	redirect := c.redirect(port)
	callback.Redirect = redirect
	query.Set("redirect_uri", redirect)
	link := authorizeURL + "?" + query.Encode()
	p.Say("Signing in to Google in your browser for %s.", c.Program)
	if p.Show != nil {
		p.Show(link, "")
	}
	p.Tunnel(redirect)
	p.OpenBrowser(link)
	wait := p.Wait(signinWait)
	p.Say("Waiting up to %s for the browser to come back to %s.", strs.Span(wait), redirect)
	code, err := callback.Wait(p.Ctx, wait, state, c.Spec)
	return code, redirect, err
}

// pasteCode handles manual OAuth sign-in when Google displays an authorization code on CodePage.
func pasteCode(p *credentials.Prompter, c Client, query url.Values) (string, string, error) {
	query.Set("redirect_uri", c.CodePage)
	link := authorizeURL + "?" + query.Encode()
	p.Say("Signing in to Google for %s.", c.Program)
	p.Say("Open the link in any browser, approve access, and paste the authorization code Google shows.")
	p.Instructions(link, "")
	stray := false
	for attempt := 1; attempt <= 2; attempt++ {
		pasted, ok := p.Ask("Authorization code", true)
		if !ok {
			return "", "", credentials.ErrCancelled
		}
		code := strings.TrimSpace(pasted)
		if code == "" {
			stray = false
			p.Say("No authorization code entered.")
			continue
		}
		// The whole address of the code page carries the state of the sign-in it belongs to, which is checked before its code is used.
		// A code alone carries none, and the PKCE verifier ties it to this sign-in at the exchange.
		if values, err := url.ParseQuery(afterQuery(code)); err == nil && values.Get("code") != "" {
			if stray = values.Has("state") && !credentials.SameState(values.Get("state"), query.Get("state")); stray {
				p.Say("The pasted address belongs to another sign-in. Paste the code Google shows for this sign-in.")
				continue
			}
			code = values.Get("code")
		}
		return code, c.CodePage, nil
	}
	if stray {
		return "", "", c.failed("state_mismatch", "The pasted addresses belong to another sign-in, so nothing was used. Start the sign-in "+
			"again.", false, nil)
	}
	return "", "", c.failed("no_code", "No authorization code was provided. Start the sign-in again.", false, nil)
}

// pasteAddress handles manual OAuth sign-in by prompting the user to paste the final loopback redirect URL.
func pasteAddress(p *credentials.Prompter, c Client, query url.Values, state string) (string, string, error) {
	port := c.Port
	if port == 0 {
		port = freePort()
	}
	redirect := c.redirect(port)
	query.Set("redirect_uri", redirect)
	link := authorizeURL + "?" + query.Encode()
	p.Say("Signing in to Google for %s.", c.Program)
	p.Say("Open the link in any browser and approve access. The browser then goes to %s, which may fail to load. Copy the full "+
		"address from the address bar and paste it.", redirect)
	p.Instructions(link, "")
	stray := false
	for attempt := 1; attempt <= 2; attempt++ {
		pasted, ok := p.Ask("Redirect URL", true)
		if !ok {
			return "", "", credentials.ErrCancelled
		}
		values, err := url.ParseQuery(afterQuery(strings.TrimSpace(pasted)))
		if err != nil || values.Get("code") == "" && values.Get("error") == "" {
			stray = false
			p.Say("Pasted text does not contain a code or error. Copy the full URL from the browser's address bar.")
			continue
		}
		// An address with another sign-in's state, or none, is refused before anything it carries is used.
		if stray = !credentials.SameState(values.Get("state"), state); stray {
			p.Say("The pasted address belongs to another sign-in, or to none. Paste the address the browser ended on for this sign-in.")
			continue
		}
		if failure := values.Get("error"); failure != "" {
			return "", "", c.failed("authorization_denied", "Google denied the sign-in: "+
				strings.TrimSuffix(strs.Filled(values.Get("error_description"), failure), ".")+".", false, nil)
		}
		return values.Get("code"), redirect, nil
	}
	if stray {
		return "", "", c.failed("state_mismatch", "The pasted addresses belong to another sign-in, so nothing was used. Start the sign-in "+
			"again.", false, nil)
	}
	return "", "", c.failed("no_code", "No redirect URL with an authorization code was provided. Start the sign-in again.", false, nil)
}

// freePort returns an available TCP port on localhost.
func freePort() int {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 8085
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// afterQuery extracts the query string from a pasted URL, or returns the input if it is already a query.
func afterQuery(text string) string {
	if _, after, found := strings.Cut(text, "?"); found {
		text = after
	}
	text, _, _ = strings.Cut(text, "#")
	return text
}

// Exchange trades an authorization code and PKCE verifier for OAuth tokens and fetches the user's email.
func Exchange(ctx context.Context, env httpx.Env, c Client, code, redirect, verifier string) (Tokens, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect}, "client_id": {c.ID},
		"client_secret": {c.Secret}, "code_verifier": {verifier}}
	started := time.Now()
	reply, err := c.post(ctx, env, 30*time.Second, form)
	if err != nil {
		return Tokens{}, c.failed("token_exchange_failed", "Could not complete the sign-in with Google: "+strs.Sentence(err.Error()), false, err)
	}
	if reply.Status != 200 {
		return Tokens{}, c.failed("token_exchange_error", "Google rejected token exchange"+said(reply)+" Start the sign-in again.", false, nil)
	}
	payload, err := reply.JSON()
	if err != nil {
		return Tokens{}, c.failed("token_exchange_invalid", "Could not read Google's token response: "+strs.Sentence(err.Error()), false, err)
	}
	tokens := issued(payload, "", started)
	switch {
	case tokens.Access == "":
		return Tokens{}, c.failed("token_exchange_no_access_token", "Google completed token exchange without returning an access token. Start the sign-in again.",
			false, nil)
	case tokens.Refresh == "":
		return Tokens{}, c.failed("token_exchange_no_refresh_token", "Google did not return a refresh token, so the session would "+
			"expire in an hour. Revoke access at https://myaccount.google.com/permissions and sign in again.", false, nil)
	}
	tokens.Email, _ = c.Identify(ctx, env, tokens.Access)
	return tokens, nil
}

// post submits a form-encoded request to Google's token endpoint.
func (c Client) post(ctx context.Context, env httpx.Env, timeout time.Duration, form url.Values) (*credentials.Reply, error) {
	header := requestHeaders(ctx, env, c.RequestHeaders, c.Headers)
	header["Content-Type"] = "application/x-www-form-urlencoded"
	return send(ctx, env, c.Plain, timeout, http.MethodPost, tokenURL, []byte(form.Encode()),
		header)
}

// dead reports whether an error code indicates the refresh token is permanently invalid and requires re-authentication.
func dead(code string) bool {
	switch code {
	case "invalid_grant", "invalid_client", "unauthorized_client", "invalid_rapt", "token_revoked", "refresh_token_revoked",
		"refresh_token_expired":
		return true
	}
	return false
}

// Refresh obtains a new access token using a refresh token.
func Refresh(ctx context.Context, env httpx.Env, c Client, refresh string, wait time.Duration) (Tokens, error) {
	if strings.TrimSpace(refresh) == "" {
		return Tokens{}, c.failed("missing_refresh_token", "This Google sign-in has no refresh token. Sign in again in /providers.", true, nil)
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {c.ID}, "client_secret": {c.Secret}}
	started := time.Now()
	reply, err := c.post(ctx, env, max(wait, 5*time.Second), form)
	if err != nil {
		return Tokens{}, c.failed("refresh_failed", "Could not reach Google to renew the sign-in: "+strs.Sentence(err.Error()), false, err)
	}
	if reply.Status != 200 {
		payload, _ := reply.JSON()
		reason := credentials.Text(payload["error"])
		failure := c.failed(cmp.Or(reason, "refresh_failed"), "Google rejected token refresh"+said(reply), dead(reason), nil)
		if failure.Relogin {
			failure.Message += " Sign in again in /providers."
		}
		if wait, ok := reply.RetryAfter(); ok {
			failure.RetryAfter = wait
		}
		return Tokens{}, failure
	}
	payload, err := reply.JSON()
	if err != nil {
		return Tokens{}, c.failed("refresh_invalid", "Could not read Google's renewal response: "+strs.Sentence(err.Error()), false, err)
	}
	tokens := issued(payload, refresh, started)
	if tokens.Access == "" {
		return Tokens{}, c.failed("refresh_no_access_token", "Google refreshed the session without returning an access token. Sign in again in /providers.", true,
			nil)
	}
	return tokens, nil
}

// issued parses a Google token response, preserving the existing refresh token if omitted and capping expiry at 24 hours.
func issued(payload map[string]any, refresh string, started time.Time) Tokens {
	tokens := Tokens{Access: credentials.Text(payload["access_token"]), Refresh: cmp.Or(credentials.Text(payload["refresh_token"]), refresh),
		ID: credentials.Text(payload["id_token"]), Scope: credentials.Text(payload["scope"])}
	seconds, _ := payload["expires_in"].(float64)
	switch {
	case seconds <= 0:
		seconds = 3600
	case seconds > 86400:
		seconds = 86400
	}
	tokens.Expiry = started.Add(time.Duration(seconds) * time.Second).UTC()
	if email := credentials.Identity(tokens.ID); email != "" {
		tokens.Email = email
	}
	return tokens
}

// Identify fetches the Google account email associated with an access token.
func (c Client) Identify(ctx context.Context, env httpx.Env, access string) (string, error) {
	header := requestHeaders(ctx, env, c.RequestHeaders, c.Headers)
	header["Authorization"] = "Bearer " + access
	reply, err := send(ctx, env, c.Plain, 15*time.Second, http.MethodGet, userinfoURL+"?alt=json", nil, header)
	if err != nil {
		return "", err
	}
	if reply.Status != 200 {
		return "", fmt.Errorf("Google's user info request returned HTTP %d.", reply.Status)
	}
	payload, err := reply.JSON()
	if err != nil {
		return "", err
	}
	return credentials.Text(payload["email"]), nil
}

// said formats a Google OAuth error response as a sentence suffix.
func said(reply *credentials.Reply) string {
	payload, _ := reply.JSON()
	if description := strs.Filled(credentials.Text(payload["error_description"]), credentials.Text(payload["error"])); description != "" {
		return ": " + strs.Sentence(description)
	}
	return fmt.Sprintf(" (HTTP %d).", reply.Status)
}
