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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	spotifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// One sign-in to Spotify running in a browser: the link the person opens, and the browser coming back to this computer or the address it
// ended on pasted, until the sign-in is kept, fails or is stopped
type Signing struct {
	ID       string
	Profile  string
	Link     string
	Redirect string
	callback *credentials.Callback
	cancel   context.CancelFunc
	done     chan struct{}
	// What it came to, set before done closes
	signin Signin
	err    error
}

// Closed once the sign-in ended, kept, failed or stopped
func (s *Signing) Done() <-chan struct{} {
	return s.done
}

// What the sign-in came to once it ended: the sign-in kept, or why there is none
func (s *Signing) Result() (Signin, error) {
	return s.signin, s.err
}

// Hands the sign-in the address the browser ended on, for a browser that could not reach this computer
func (s *Signing) Deliver(pasted string) error {
	return s.callback.Deliver(pasted)
}

// Stops the sign-in while it waits
func (s *Signing) Cancel() {
	s.cancel()
}

// Why Spotify would refuse the redirect address, in sentences; empty for one it takes. Spotify takes http only on the loopback addresses
// written as numbers and https on any address, wants the port named and refuses localhost
func Unusable(redirect string) string {
	address, err := url.Parse(strings.TrimSpace(redirect))
	switch {
	case strings.TrimSpace(redirect) == "":
		return "No redirect address is set. Set Redirect address to " + spotifyconfig.DefaultRedirect + " in /spotify."
	case err != nil || address.Host == "":
		return "The redirect address " + redirect + " can't be read. Write it as " + spotifyconfig.DefaultRedirect + "."
	case strings.EqualFold(address.Hostname(), "localhost"):
		return "Spotify refuses localhost in a redirect address. Write 127.0.0.1 in its place: " + spotifyconfig.DefaultRedirect + "."
	case address.Scheme != "http" && address.Scheme != "https":
		return "The redirect address " + redirect + " must start with http:// or https://."
	case address.Port() == "":
		return "The redirect address " + redirect + " must name its port, such as " + spotifyconfig.DefaultRedirect + "."
	case address.Hostname() != "127.0.0.1" && address.Hostname() != "::1":
		return "The redirect address " + redirect + " must point to this computer as 127.0.0.1, so the browser comes back to icebath."
	}
	return ""
}

// What a sign-in of the profile needs before it can start, in sentences; empty when it has it
func Unready(cfg *config.Config) string {
	redirect := strings.TrimSpace(cfg.GetString(spotifyconfig.Redirect))
	if strings.TrimSpace(cfg.GetString(spotifyconfig.ClientID)) == "" {
		return "Spotify signs you in through an app of your own. Make one at " + spotifyconfig.Dashboard + " with the redirect address " +
			cmp.Or(redirect, spotifyconfig.DefaultRedirect) + " and Web API checked, then set its Client ID in /spotify."
	}
	return Unusable(redirect)
}

// Starts a sign-in of the profile in a browser, stopping one already running for it: the redirect address of the settings listened on, the
// link made with PKCE and a state, then left to run until the browser comes back, the address it ended on is pasted, Sign-in wait passes
// or it is stopped. A sign-in kept replaces the one before
func (a *Accounts) SignIn(cfg *config.Config) (*Signing, error) {
	if why := Unready(cfg); why != "" {
		return nil, credentials.Failed(Provider, "signin_unready", why, false, nil)
	}
	profile := cfg.Profile()
	clientID := strings.TrimSpace(cfg.GetString(spotifyconfig.ClientID))
	redirect := strings.TrimSpace(cfg.GetString(spotifyconfig.Redirect))
	// The sign-in running for the profile goes, and so does one of another profile waiting on the same address, whose port this one takes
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

// Waits for the browser, swaps the code for tokens, reads who signed in and keeps it all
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

// Who the new sign-in is of, read from GET /me. Spotify refusing it is the sign-in failing, as no call of the tools would go through: most
// often the account is not among the users of the app, or the app's owner has no Premium. A /me that can't be reached leaves the names empty
func (a *Accounts) me(ctx context.Context, cfg *config.Config, signin Signin) (string, string, error) {
	base := apiBase(cfg)
	answer, err := web.Send(ctx, cfg, web.Request{URL: base + "/me", Header: map[string]string{"Authorization": "Bearer " + signin.Access},
		Timeout: cfg.GetDuration(spotifyconfig.Timeout)})
	if err != nil {
		return "", "", nil
	}
	if answer.Status == http.StatusForbidden || answer.Status == http.StatusUnauthorized {
		detail, _ := said(answer.Body)
		message := "Spotify signed you in, but refuses the app of the Client ID for this account. Add your Spotify account under User " +
			"Management of the app at " + spotifyconfig.Dashboard + ", and check that the account that made the app has Premium, which " +
			"Spotify asks of it"
		if detail != "" {
			message += ". Spotify said: " + strings.TrimSuffix(detail, ".")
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

// Running sign-in of the profile by its id, false once it ended or for another
func (a *Accounts) Signing(profile, id string) (*Signing, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.running[profile]
	if !ok || id != "" && s.ID != id {
		return nil, false
	}
	return s, true
}

// Stops the sign-in running for the profile, if one is, and waits a moment for it to let go of the port it listens on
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

// Lets go of a sign-in that ended, unless another took its place
func (a *Accounts) forget(s *Signing) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running[s.Profile] == s {
		delete(a.running, s.Profile)
	}
}

// Stops every sign-in running, as icebath exits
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

// What a failed sign-in comes to as a person reads it: why, and what to do
func Said(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case credentials.Cancelled(err):
		return "The sign-in to Spotify stopped before it finished."
	case credentials.Unreachable(err):
		return "icebath could not reach Spotify, so the sign-in stopped. Check your internet connection or proxy, then sign in again."
	}
	if failure, ok := errors.AsType[*credentials.AuthError](err); ok {
		return strs.Full(failure.Message)
	}
	return fmt.Sprintf("The sign-in to Spotify failed: %s", strs.Full(err.Error()))
}
