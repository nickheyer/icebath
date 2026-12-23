package account

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	spotifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// In-progress Spotify browser OAuth PKCE sign-in session
type Signing struct {
	ID       string
	Profile  string
	Link     string
	Redirect string
	callback *credentials.Callback
	cancel   context.CancelFunc
	done     chan struct{}
	// Final credentials or error, populated before done is closed
	signin Signin
	err    error
}

// Returns a channel closed when the sign-in completes, fails, or is canceled
func (s *Signing) Done() <-chan struct{} {
	return s.done
}

// Returns the completed credentials or error after Done closes
func (s *Signing) Result() (Signin, error) {
	return s.signin, s.err
}

// Submits a pasted browser redirect URL for headless or remote sign-in flows
func (s *Signing) Deliver(pasted string) error {
	return s.callback.Deliver(pasted)
}

// Cancels the in-progress sign-in flow
func (s *Signing) Cancel() {
	s.cancel()
}

// Validates redirect as an explicit loopback IP URL with a port, returning a user-facing error if invalid
func Unusable(redirect string) string {
	address, err := url.Parse(strings.TrimSpace(redirect))
	switch {
	case strings.TrimSpace(redirect) == "":
		return "No redirect address is configured. Set " + spotifyconfig.Redirect + " to " + spotifyconfig.DefaultRedirect + "."
	case err != nil || address.Host == "":
		return "The redirect address " + redirect + " is invalid. Use " + spotifyconfig.DefaultRedirect + "."
	case strings.EqualFold(address.Hostname(), "localhost"):
		return "Spotify rejects localhost in redirect addresses. Use 127.0.0.1 instead: " + spotifyconfig.DefaultRedirect + "."
	case address.Scheme != "http" && address.Scheme != "https":
		return "The redirect address " + redirect + " must start with http:// or https://."
	case address.Port() == "":
		return "The redirect address " + redirect + " must include a port, such as " + spotifyconfig.DefaultRedirect + "."
	case address.Hostname() != "127.0.0.1" && address.Hostname() != "::1":
		return "The redirect address " + redirect + " must point to 127.0.0.1 so the browser returns to icebath."
	}
	return ""
}

// Returns setup instructions if cfg is missing required Spotify client configuration
func Unready(cfg *config.Config) string {
	redirect := strings.TrimSpace(cfg.GetString(spotifyconfig.Redirect))
	if strings.TrimSpace(cfg.GetString(spotifyconfig.ClientID)) == "" {
		return "Spotify requires your own app credentials. Create an app at " + spotifyconfig.Dashboard + " with redirect address " +
			cmp.Or(redirect, spotifyconfig.DefaultRedirect) + " and Web API checked, then set its Client ID in " + spotifyconfig.ClientID + "."
	}
	return Unusable(redirect)
}

// Starts a PKCE browser sign-in flow for cfg's profile, canceling any conflicting listener first
func (a *Accounts) SignIn(cfg *config.Config) (*Signing, error) {
	if why := Unready(cfg); why != "" {
		return nil, credentials.Failed(Provider, "signin_unready", why, false, nil)
	}
	profile := cfg.Profile()
	clientID := strings.TrimSpace(cfg.GetString(spotifyconfig.ClientID))
	redirect := strings.TrimSpace(cfg.GetString(spotifyconfig.Redirect))
	// Cancel any existing flow for this profile or using the same callback port
	a.mu.Lock()
	var stopped []string
	for name, running := range a.running {
		if name == profile || running.Redirect == redirect {
			stopped = append(stopped, name)
		}
	}
	a.mu.Unlock()
	for _, name := range stopped {
		a.Stop(name)
	}
	callback, err := credentials.ListenOn(redirect, "Spotify", "spotify_callback_busy", filepath.Join(Dir(cfg), Certs))
	if err != nil {
		return nil, err
	}
	verifier, challenge := credentials.PKCE(64)
	state := strs.Token(24)
	// The listener refuses a return or a pasted address with another sign-in's state, or none, from before the link is handed out.
	callback.Expect(state)
	scopes := strings.Join(Scopes(cfg), " ")
	accounts := accountsBase(cfg)
	query := url.Values{"client_id": {clientID}, "response_type": {"code"}, "redirect_uri": {redirect}, "scope": {scopes}, "state": {state},
		"code_challenge_method": {"S256"}, "code_challenge": {challenge}}
	wait := cfg.GetDuration(spotifyconfig.SigninTimeout)
	ctx, cancel := context.WithTimeout(context.Background(), wait+time.Minute)
	s := &Signing{ID: strs.Token(12), Profile: profile, Link: accounts + "/authorize?" + query.Encode(), Redirect: redirect, callback: callback,
		cancel: cancel, done: make(chan struct{})}
	a.mu.Lock()
	a.running[profile] = s
	a.mu.Unlock()
	go func() {
		defer close(s.done)
		defer cancel()
		defer a.forget(s)
		s.signin, s.err = a.finish(ctx, cfg, s, wait, state, Signin{ClientID: clientID, Redirect: redirect, Accounts: accounts, Asked: scopes},
			verifier)
	}()
	return s, nil
}

// Awaits the OAuth callback, exchanges the authorization code for tokens, and stores the credentials
func (a *Accounts) finish(ctx context.Context, cfg *config.Config, s *Signing, wait time.Duration, state string, signin Signin,
	verifier string) (Signin, error) {
	code, err := s.callback.Wait(ctx, wait, state, Provider)
	if err != nil {
		return Signin{}, err
	}
	payload, err := token(ctx, cfg, signin.Accounts, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {signin.Redirect},
		"client_id": {signin.ClientID}, "code_verifier": {verifier}}, "finish the sign-in")
	if err != nil {
		return Signin{}, err
	}
	signin = made(signin, payload)
	user, name, err := a.me(ctx, cfg, signin)
	if err != nil {
		return Signin{}, err
	}
	signin.User, signin.Name = user, name
	release, err := locked(ctx, cfg)
	if err != nil {
		return Signin{}, err
	}
	defer release()
	if err := a.write(cfg, signin); err != nil {
		return Signin{}, err
	}
	return signin, nil
}

// Fetches the authenticated user's ID and display name from GET /me, failing if Spotify rejects the app or user
func (a *Accounts) me(ctx context.Context, cfg *config.Config, signin Signin) (string, string, error) {
	base := apiBase(cfg)
	answer, err := web.Send(ctx, cfg, web.Request{URL: base + "/me", Header: map[string]string{"Authorization": "Bearer " + signin.Access},
		Timeout: cfg.GetDuration(spotifyconfig.Timeout)})
	if err != nil {
		return "", "", nil
	}
	if answer.Status == http.StatusForbidden || answer.Status == http.StatusUnauthorized {
		detail, _ := said(answer.Body)
		message := "Spotify signed you in, but rejected the Client ID's app for this account. Add your Spotify account under User " +
			"Management for the app at " + spotifyconfig.Dashboard + ", and verify that the app owner has Spotify Premium"
		if detail != "" {
			message += ". Spotify error: " + strings.TrimSuffix(detail, ".")
		}
		return "", "", credentials.Failed(Provider, "app_refused", message+".", false, nil)
	}
	var who struct {
		ID   string `json:"id"`
		Name string `json:"display_name"`
	}
	if answer.Status >= http.StatusBadRequest || answer.Decode(&who) != nil {
		return "", "", nil
	}
	return who.ID, who.Name, nil
}

// Returns the active sign-in flow for profile, optionally matching id
func (a *Accounts) Signing(profile, id string) (*Signing, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.running[profile]
	if !ok || id != "" && s.ID != id {
		return nil, false
	}
	return s, true
}

// Cancels an active sign-in flow for profile and waits briefly for its listener to close
func (a *Accounts) Stop(profile string) {
	a.mu.Lock()
	s := a.running[profile]
	delete(a.running, profile)
	a.mu.Unlock()
	if s == nil {
		return
	}
	s.cancel()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-s.done:
	case <-timer.C:
	}
}

// Removes a completed sign-in flow unless replaced by a newer one
func (a *Accounts) forget(s *Signing) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running[s.Profile] == s {
		delete(a.running, s.Profile)
	}
}

// Cancels all active sign-in flows on shutdown
func (a *Accounts) Close() error {
	a.mu.Lock()
	running := make([]*Signing, 0, len(a.running))
	for _, s := range a.running {
		running = append(running, s)
	}
	a.mu.Unlock()
	for _, s := range running {
		s.cancel()
	}
	return nil
}

// Formats a sign-in error into a user-facing message
func Said(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case credentials.Cancelled(err):
		return "Spotify sign-in was canceled before completion."
	case credentials.Unreachable(err):
		return "icebath could not reach Spotify, so sign-in stopped. Check your internet connection or proxy, then try again."
	}
	if failure, ok := errors.AsType[*credentials.AuthError](err); ok {
		return strs.Full(failure.Message)
	}
	return fmt.Sprintf("Spotify sign-in failed: %s", strs.Full(err.Error()))
}
