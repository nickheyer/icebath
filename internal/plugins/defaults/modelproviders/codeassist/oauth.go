// Package codeassist holds what the providers that sign in to Google's Code Assist API share: Google's sign-in of an installed program's
// client, the setup that gives an account its Code Assist project, the credentials of its accounts, those it borrows from the program on
// this computer, and the account's limits
package codeassist

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Google's endpoints of a sign-in
const (
	AuthorizeURL = "https://accounts.google.com/o/oauth2/v2/auth"
	TokenURL     = "https://oauth2.googleapis.com/token"
	UserinfoURL  = "https://www.googleapis.com/oauth2/v2/userinfo"
)

// Google's endpoints as a sign-in calls them, which a test points at a server of its own
var authorizeURL, tokenURL, userinfoURL = AuthorizeURL, TokenURL, UserinfoURL

// Ways a sign-in may go, as a provider's sign-in setting names them
const (
	// Through a browser on this computer, which comes back to icebath by itself, when one can be opened here; otherwise by pasting
	FlowAuto = "auto"
	// Through a browser on this computer, which comes back to icebath by itself
	FlowBrowser = "browser"
	// Through a browser anywhere, what it ends on pasted back into icebath
	FlowPaste = "paste"
)

// Longest a sign-in waits for the browser or the pasted answer
const signinWait = 5 * time.Minute

// Google sign-in of an installed program's client, as icebath signs in with it
type Client struct {
	// Kind of provider it signs in, by the name of its spec, and the program whose client it is, as messages name it
	Spec, Program string
	ID, Secret    string
	Scopes        []string
	// Loopback redirect the client takes: its host as the redirect writes it, its port, 0 for any free one, and its path
	Host string
	Port int
	Path string
	// Page of Google's that shows the code of a sign-in for pasting, the redirect of a sign-in whose browser can't come back to this
	// computer. Empty for a client without one, whose pasted sign-in takes the address the browser ended on instead
	CodePage string
	// Asks for consent at each sign-in, so Google always gives a refresh token
	Consent bool
	// Calls Google as the program's own client does, over HTTP/1.1 alone with only the headers it sends
	Plain bool
	// Headers sent for token exchange, refresh and user-info requests. Fixed values override dynamic ones.
	Headers        map[string]string
	RequestHeaders RequestHeaders
}

// Tokens a sign-in or a renewal gave, and who they sign in as
type Tokens struct {
	Access, Refresh, ID string
	// Scopes Google granted, as it lists them
	Scope string
	// When the access token stops working
	Expiry time.Time
	// Email of the Google account, empty when Google didn't say
	Email string
}

func (c Client) failed(code, message string, relogin bool, cause error) *credentials.AuthError {
	return credentials.Failed(c.Spec, code, message, relogin, cause)
}

// SignIn signs a Google account in with the client, through a browser that comes back to icebath or by pasting what the browser shows, as
// the flow and the computer allow. The account's email is asked of Google once it signed in
func SignIn(p *credentials.Prompter, c Client, flow string) (Tokens, error) {
	if flow == "" || flow == FlowAuto {
		flow = FlowPaste
		if Browsable(p) {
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
	p.Say("Finishing the sign-in with Google.")
	return Exchange(p.Ctx, p.Env, c, code, redirect, verifier)
}

// Browsable says whether a browser on this computer can be opened for a sign-in and can come back to it: one the sign-in may open, not in
// a session of another computer or a container, and on Linux in a graphical session
func Browsable(p *credentials.Prompter) bool {
	if !p.Browser || p.Open == nil || credentials.Remote() || install.Contained() {
		return false
	}
	getenv := p.Env
	if getenv == nil {
		getenv = os.Getenv
	}
	if runtime.GOOS == "linux" && getenv("DISPLAY") == "" && getenv("WAYLAND_DISPLAY") == "" && getenv("MIR_SOCKET") == "" {
		return false
	}
	return getenv("BROWSER") != "www-browser"
}

// Redirect of the client's loopback address on the port
func (c Client) redirect(port int) string {
	return "http://" + net.JoinHostPort(cmp.Or(c.Host, "127.0.0.1"), strconv.Itoa(port)) + c.Path
}

// Sign-in in a browser of this computer, its redirect caught by a server of icebath on the client's loopback address
func browser(p *credentials.Prompter, c Client, query url.Values, state string) (string, string, error) {
	busy := c.Spec + "_port_busy"
	callback, err := credentials.Listen("127.0.0.1", c.Port, c.Path, "your Google account", busy)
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
	p.Say("")
	p.Say("Signing in to your Google account in the browser, as %s does.", c.Program)
	p.Say("Open this address in your browser to allow it: %s", link)
	if p.Show != nil {
		p.Show(link, "")
	}
	p.Tunnel(redirect)
	p.OpenBrowser(link, "The address is open in your browser.", "Your browser could not be opened, so open the address yourself.")
	wait := p.Wait(signinWait)
	p.Pending(fmt.Sprintf("Waiting up to %s for your browser to come back to %s.", strs.Span(wait), redirect))
	code, err := callback.Wait(p.Ctx, wait, state, c.Spec)
	return code, redirect, err
}

// Sign-in in a browser anywhere, the code Google's own page shows pasted back
func pasteCode(p *credentials.Prompter, c Client, query url.Values) (string, string, error) {
	query.Set("redirect_uri", c.CodePage)
	link := authorizeURL + "?" + query.Encode()
	p.Say("")
	p.Say("Signing in to your Google account, as %s does.", c.Program)
	p.Say("Open this address in a browser on any computer and allow it. Google then shows a code to paste here.")
	p.Instructions(link, "")
	for attempt := 1; attempt <= 2; attempt++ {
		pasted, ok := p.Ask("Code Google showed", true)
		if !ok {
			return "", "", credentials.ErrCancelled
		}
		if code := strings.TrimSpace(pasted); code != "" {
			// A whole address pasted instead holds the code in its query
			if values, err := url.ParseQuery(afterQuery(code)); err == nil && values.Get("code") != "" {
				code = values.Get("code")
			}
			return code, c.CodePage, nil
		}
		p.Say("No code was pasted.")
	}
	return "", "", c.failed("no_code", "No code was pasted, so the sign-in stopped. Start it again.", false, nil)
}

// Sign-in in a browser anywhere, the address it ended on pasted back: the browser goes to the client's loopback address, which only loads
// on the computer icebath runs on, and the address holds the code whether or not it loaded
func pasteAddress(p *credentials.Prompter, c Client, query url.Values, state string) (string, string, error) {
	port := c.Port
	if port == 0 {
		port = freePort()
	}
	redirect := c.redirect(port)
	query.Set("redirect_uri", redirect)
	link := authorizeURL + "?" + query.Encode()
	p.Say("")
	p.Say("Signing in to your Google account, as %s does.", c.Program)
	p.Say("Open this address in a browser on any computer and allow it. The browser then goes to an address starting with %s, which may "+
		"not load. Copy that whole address from the address bar and paste it here.", redirect)
	p.Instructions(link, "")
	for attempt := 1; attempt <= 2; attempt++ {
		pasted, ok := p.Ask("Address the browser ended on", true)
		if !ok {
			return "", "", credentials.ErrCancelled
		}
		values, err := url.ParseQuery(afterQuery(strings.TrimSpace(pasted)))
		if err != nil || values.Get("code") == "" && values.Get("error") == "" {
			p.Say("The pasted text has neither a code nor an error. Copy the full address from the browser's address bar.")
			continue
		}
		if failure := values.Get("error"); failure != "" {
			return "", "", c.failed("authorization_denied", "Google refused the sign-in. It said: "+
				strings.TrimSuffix(strs.Filled(values.Get("error_description"), failure), ".")+".", false, nil)
		}
		if values.Get("state") != state {
			return "", "", c.failed("state_mismatch", "The pasted address did not come from this sign-in, so it was refused. Start the sign-in again.",
				false, nil)
		}
		return values.Get("code"), redirect, nil
	}
	return "", "", c.failed("no_code", "No address with a code was pasted, so the sign-in stopped. Start it again.", false, nil)
}

// A loopback port no program of this computer listens on now, for a redirect that must name one
func freePort() int {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 8085
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port
}

// Query of a pasted address, or the text itself when it is a query already
func afterQuery(text string) string {
	if _, after, found := strings.Cut(text, "?"); found {
		text = after
	}
	text, _, _ = strings.Cut(text, "#")
	return text
}

// Exchange swaps a sign-in's code for its tokens at Google, with the verifier its PKCE challenge was made from, and asks who signed in
func Exchange(ctx context.Context, env httpx.Env, c Client, code, redirect, verifier string) (Tokens, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect}, "client_id": {c.ID},
		"client_secret": {c.Secret}, "code_verifier": {verifier}}
	started := time.Now()
	reply, err := c.post(ctx, env, 30*time.Second, form)
	if err != nil {
		return Tokens{}, c.failed("token_exchange_failed", fmt.Sprintf("icebath could not finish the sign-in with Google: %v.", err), false, err)
	}
	if reply.Status != 200 {
		return Tokens{}, c.failed("token_exchange_error", "Google refused to finish the sign-in"+said(reply)+" Start the sign-in again.", false, nil)
	}
	payload, err := reply.JSON()
	if err != nil {
		return Tokens{}, c.failed("token_exchange_invalid", fmt.Sprintf("Google's answer to the sign-in can't be read: %v.", err), false, err)
	}
	tokens := issued(payload, "", started)
	switch {
	case tokens.Access == "":
		return Tokens{}, c.failed("token_exchange_no_access_token", "Google finished the sign-in without sending a token. Start the sign-in again.",
			false, nil)
	case tokens.Refresh == "":
		return Tokens{}, c.failed("token_exchange_no_refresh_token", "Google finished the sign-in without a token that renews it, so it would "+
			"stop within the hour. Remove icebath's access at https://myaccount.google.com/permissions, then sign in again.", false, nil)
	}
	tokens.Email, _ = c.Identify(ctx, env, tokens.Access)
	return tokens, nil
}

// post sends a form to Google's token endpoint
func (c Client) post(ctx context.Context, env httpx.Env, timeout time.Duration, form url.Values) (*credentials.Reply, error) {
	header := requestHeaders(ctx, env, c.RequestHeaders, c.Headers)
	header["Content-Type"] = "application/x-www-form-urlencoded"
	return send(ctx, env, c.Plain, timeout, http.MethodPost, tokenURL, []byte(form.Encode()),
		header)
}

// Reasons Google refuses a renewal with that only signing in again fixes
var dead = map[string]bool{"invalid_grant": true, "invalid_client": true, "unauthorized_client": true, "invalid_rapt": true,
	"token_revoked": true, "refresh_token_revoked": true, "refresh_token_expired": true}

// Refresh renews a sign-in with its refresh token, which Google keeps unless it sends a new one
func Refresh(ctx context.Context, env httpx.Env, c Client, refresh string, wait time.Duration) (Tokens, error) {
	if strings.TrimSpace(refresh) == "" {
		return Tokens{}, c.failed("missing_refresh_token", "This Google sign-in keeps no way to renew itself. Sign in again in /providers.", true, nil)
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {c.ID}, "client_secret": {c.Secret}}
	started := time.Now()
	reply, err := c.post(ctx, env, max(wait, 5*time.Second), form)
	if err != nil {
		return Tokens{}, c.failed("refresh_failed", fmt.Sprintf("icebath could not reach Google to renew the sign-in: %v.", err), false, err)
	}
	if reply.Status != 200 {
		payload, _ := reply.JSON()
		reason := credentials.Text(payload["error"])
		failure := c.failed(cmp.Or(reason, "refresh_failed"), "Google refused to renew the sign-in"+said(reply), dead[reason], nil)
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
		return Tokens{}, c.failed("refresh_invalid", fmt.Sprintf("Google's answer to renewing the sign-in can't be read: %v.", err), false, err)
	}
	tokens := issued(payload, refresh, started)
	if tokens.Access == "" {
		return Tokens{}, c.failed("refresh_no_access_token", "Google renewed the sign-in without sending a token. Sign in again in /providers.", true,
			nil)
	}
	return tokens, nil
}

// Tokens of an answer of Google's token endpoint, the refresh token kept when none came, the expiry counted from when it was asked and
// capped at a day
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

// Identify asks Google which account the access token signs in as, giving its email
func (c Client) Identify(ctx context.Context, env httpx.Env, access string) (string, error) {
	header := requestHeaders(ctx, env, c.RequestHeaders, c.Headers)
	header["Authorization"] = "Bearer " + access
	reply, err := send(ctx, env, c.Plain, 15*time.Second, http.MethodGet, userinfoURL+"?alt=json", nil, header)
	if err != nil {
		return "", err
	}
	if reply.Status != 200 {
		return "", fmt.Errorf("Google answered the question of who signed in with HTTP status %d.", reply.Status)
	}
	payload, err := reply.JSON()
	if err != nil {
		return "", err
	}
	return credentials.Text(payload["email"]), nil
}

// What Google said with a refusal, as the rest of a sentence: its error and description, or its HTTP status
func said(reply *credentials.Reply) string {
	payload, _ := reply.JSON()
	if description := strs.Filled(credentials.Text(payload["error_description"]), credentials.Text(payload["error"])); description != "" {
		return ". Google said: " + strs.Sentence(description)
	}
	return fmt.Sprintf(", with HTTP status %d.", reply.Status)
}
