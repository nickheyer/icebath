// The Spotify account of each profile: its sign-in kept in the profile's folder and renewed before it expires, the sign-ins running in a
// browser, and the Web API called on it
package account

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	spotifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Folder of a profile the Spotify sign-in is kept in, its file, named as every sign-in store is so no export of the profile carries it, the
// lock its changes take, and the folder of the certificate an https redirect is served with
const (
	Folder = "spotify"
	File   = "auth.json"
	lock   = "auth.json.lock"
	Certs  = "loopback"
)

// Kind of provider the failures of the sign-in name
const Provider = "spotify"

// How long before it expires an access token is renewed, how long one lives when Spotify says nothing of it, and longest a change of the
// sign-in waits for another process changing it
const (
	skew    = 2 * time.Minute
	defLife = time.Hour
	held    = 30 * time.Second
)

// What a sign-in keeps
type Signin struct {
	ClientID string `json:"client_id"`
	Redirect string `json:"redirect_uri"`
	// Address the sign-in was made at, where it is renewed
	Accounts string `json:"accounts_base_url"`
	// Permissions asked for and those Spotify gave, separated by spaces
	Asked   string    `json:"scope"`
	Granted string    `json:"granted_scope"`
	Type    string    `json:"token_type"`
	Access  string    `json:"access_token"`
	Refresh string    `json:"refresh_token"`
	Made    time.Time `json:"obtained_at"`
	Expires time.Time `json:"expires_at"`
	// Who signed in: the Spotify user id and the name the account shows
	User string `json:"user_id"`
	Name string `json:"display_name"`
	// Why Spotify refused to renew it for good, which only a new sign-in mends. Empty while it renews
	Refused string `json:"refused,omitempty"`
}

// Whether the sign-in can call the Web API: an access token that holds or can be renewed, and no refusal
func (s Signin) Usable() bool {
	return s.Access != "" && s.Refused == "" && (s.Refresh != "" || time.Now().Before(s.Expires))
}

// Whether the access token is to be renewed before a call
func (s Signin) due() bool {
	return s.Access == "" || time.Until(s.Expires) < skew
}

// Permissions the sign-in holds, those asked for when Spotify named none
func (s Signin) Scopes() []string {
	return strings.Fields(cmp.Or(s.Granted, s.Asked))
}

// Name of the user signed in, as a user reads it: the name the account shows, otherwise its user id
func (s Signin) Who() string {
	return cmp.Or(strings.TrimSpace(s.Name), s.User)
}

// What reading the sign-in of a profile came to
type kept struct {
	signin Signin
	found  bool
	err    error
}

// One count of calls of the Web API: the profile they were of and how they ended
type tally struct{ profile, outcome string }

// The Spotify accounts of every profile
type Accounts struct {
	config *config.Config
	files  credentials.Files[kept]
	mu     sync.Mutex
	// Sign-in running for each profile, at most one
	running map[string]*Signing
	// Calls of the Web API by profile and how they ended, since the process started
	tallies map[tally]int
}

func New(cfg *config.Config) *Accounts {
	return &Accounts{config: cfg, running: map[string]*Signing{}, tallies: map[tally]int{}}
}

// Folder the Spotify sign-in of the profile of the settings is kept in
func Dir(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), Folder)
}

// File the Spotify sign-in of the profile of the settings is kept in
func Path(cfg *config.Config) string {
	return filepath.Join(Dir(cfg), File)
}

// Permissions a sign-in of the profile asks for: those the settings name, each once, otherwise those the tools use
func Scopes(cfg *config.Config) []string {
	var out []string
	for _, scope := range cfg.GetStringSlice(spotifyconfig.Scopes) {
		if scope = strings.TrimSpace(scope); scope != "" && !slices.Contains(out, scope) {
			out = append(out, scope)
		}
	}
	if len(out) == 0 {
		return slices.Clone(spotifyconfig.DefaultScopes)
	}
	return out
}

// Permissions the tools use that the sign-in does not hold
func Missing(signin Signin) []string {
	held := signin.Scopes()
	var out []string
	for _, scope := range spotifyconfig.DefaultScopes {
		if !slices.Contains(held, scope) {
			out = append(out, scope)
		}
	}
	return out
}

// Permissions the sign-in holds beyond those the tools use
func Beyond(signin Signin) []string {
	var out []string
	for _, scope := range signin.Scopes() {
		if !slices.Contains(spotifyconfig.DefaultScopes, scope) {
			out = append(out, scope)
		}
	}
	return out
}

// Reads the sign-in kept at the path, false when none is
func read(path string) kept {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return kept{}
	}
	if err != nil {
		return kept{err: err}
	}
	var signin Signin
	if err := json.Unmarshal(data, &signin); err != nil {
		return kept{err: fmt.Errorf("The Spotify sign-in in %s can't be read, so sign in to Spotify again in /spotify.", path)}
	}
	return kept{signin: signin, found: signin.Access != ""}
}

// The sign-in kept for the profile of the settings, false when it has none. Read again only once its file changed
func (a *Accounts) Kept(cfg *config.Config) (Signin, bool, error) {
	path := Path(cfg)
	k := a.files.Read(path, func() kept { return read(path) })
	return k.signin, k.found, k.err
}

// The sign-in of the profile when it can call the Web API, for the standing of the tools: read from its file, nothing renewed
func (a *Accounts) Glance(cfg *config.Config) (Signin, bool) {
	signin, found, err := a.Kept(cfg)
	return signin, err == nil && found && signin.Usable()
}

// Keeps the sign-in for the profile, readable by this user alone
func (a *Accounts) write(cfg *config.Config, signin Signin) error {
	data, err := json.MarshalIndent(signin, "", "  ")
	if err != nil {
		return err
	}
	path := Path(cfg)
	defer a.files.Forget(path)
	return fsx.Write(path, data, 0o600)
}

// Takes the lock every change of the sign-in of the profile takes, of whichever process makes it
func locked(ctx context.Context, cfg *config.Config) (func(), error) {
	return fsx.Lock(ctx, filepath.Join(Dir(cfg), lock), held)
}

// Failure of a profile that has no sign-in
func signedOut() error {
	return credentials.Failed(Provider, "signed_out", "This profile is not signed in to Spotify. Sign in to Spotify in /spotify first.", true, nil)
}

// Failure of a sign-in Spotify refused to renew
func refused(why string) error {
	return credentials.Failed(Provider, "refused", strings.TrimSuffix(why, ".")+". Sign in to Spotify again in /spotify.", true, nil)
}

// The sign-in of the profile with an access token that holds: renewed first when it is about to expire, or when it is still the token stale,
// which Spotify just refused. Renewals of several processes take turns, a process that waited reading what the one before it kept. A
// renewal Spotify refuses for good is kept as such, so nothing asks again until the user signs in again
func (a *Accounts) Token(ctx context.Context, cfg *config.Config, stale string) (Signin, error) {
	signin, found, err := a.Kept(cfg)
	switch {
	case err != nil:
		return Signin{}, err
	case !found:
		return Signin{}, signedOut()
	case signin.Refused != "":
		return Signin{}, refused(signin.Refused)
	case !signin.due() && (stale == "" || signin.Access != stale):
		return signin, nil
	}
	release, err := locked(ctx, cfg)
	if err != nil {
		return Signin{}, err
	}
	defer release()
	current := read(Path(cfg))
	signin = current.signin
	switch {
	case current.err != nil:
		return Signin{}, current.err
	case !current.found:
		return Signin{}, signedOut()
	case signin.Refused != "":
		return Signin{}, refused(signin.Refused)
	case !signin.due() && (stale == "" || signin.Access != stale):
		return signin, nil
	}
	renewed, err := a.renew(ctx, cfg, signin)
	if err != nil {
		if failure, ok := errors.AsType[*credentials.AuthError](err); ok && failure.Relogin {
			signin.Refused = failure.Message
			if kept := a.write(cfg, signin); kept != nil {
				return Signin{}, errors.Join(err, kept)
			}
		}
		return Signin{}, err
	}
	if err := a.write(cfg, renewed); err != nil {
		return Signin{}, err
	}
	return renewed, nil
}

// Address the sign-in is renewed at: where it was made, otherwise where the settings say
func accountsOf(cfg *config.Config, signin Signin) string {
	if signin.Accounts != "" {
		return strings.TrimRight(signin.Accounts, "/")
	}
	return accountsBase(cfg)
}

// Address the settings say Spotify signs in at
func accountsBase(cfg *config.Config) string {
	return strings.TrimRight(cmp.Or(strings.TrimSpace(cfg.GetString(spotifyconfig.AccountsBase)), spotifyconfig.DefaultAccounts), "/")
}

// renew renews the sign-in with its refresh token. It returns a new access token, a new refresh token if Spotify sends a new refresh
// token, and the sign-in's current permissions.
func (a *Accounts) renew(ctx context.Context, cfg *config.Config, signin Signin) (Signin, error) {
	if signin.Refresh == "" {
		return Signin{}, credentials.Failed(Provider, "no_refresh_token", "The Spotify sign-in has nothing to renew it with", true, nil)
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {signin.Refresh},
		"client_id": {cmp.Or(signin.ClientID, strings.TrimSpace(cfg.GetString(spotifyconfig.ClientID)))}}
	payload, err := token(ctx, cfg, accountsOf(cfg, signin), form, "renew the sign-in")
	if err != nil {
		return Signin{}, err
	}
	return made(signin, payload), nil
}

// What the token endpoint answered: the payload of a token, otherwise why it refused or could not be reached, a refusal of the grant or the
// client being one only a new sign-in mends
func token(ctx context.Context, cfg *config.Config, accounts string, form url.Values, what string) (map[string]any, error) {
	reply, err := credentials.PostForm(ctx, credentials.Client(cfg.Getenv, cfg.GetDuration(spotifyconfig.Timeout)), accounts+"/api/token", form, nil)
	if err != nil {
		failure := credentials.Failed(Provider, "token_unreachable", "icebath could not reach Spotify to "+what+": "+strings.TrimSuffix(err.Error(), "."),
			false, err)
		return nil, failure
	}
	payload, _ := reply.JSON()
	if reply.Status >= http.StatusBadRequest {
		code := credentials.Text(payload["error"])
		detail := cmp.Or(credentials.Text(payload["error_description"]), code, reply.Text())
		message := fmt.Sprintf("Spotify refused to %s, with HTTP status %d", what, reply.Status)
		if detail != "" {
			message += ". It said: " + strings.TrimSuffix(detail, ".")
		}
		relogin := reply.Status == http.StatusBadRequest || reply.Status == http.StatusUnauthorized
		failure := credentials.Failed(Provider, cmp.Or(code, "token_refused"), message, relogin, nil)
		if wait, ok := reply.RetryAfter(); ok {
			failure.RetryAfter = wait
		}
		return nil, failure
	}
	if payload == nil || credentials.Text(payload["access_token"]) == "" {
		return nil, credentials.Failed(Provider, "token_invalid", "Spotify answered without an access token when asked to "+what, false, nil)
	}
	return payload, nil
}

// The sign-in after a token answer over the one before: the new access token, the refresh token Spotify gave otherwise the one kept, the
// permissions it granted otherwise those kept, and when it expires
func made(signin Signin, payload map[string]any) Signin {
	now := time.Now().UTC()
	life := defLife
	if seconds, ok := config.Whole(payload["expires_in"]); ok && seconds > 0 {
		life = time.Duration(seconds) * time.Second
	}
	signin.Access = credentials.Text(payload["access_token"])
	signin.Refresh = cmp.Or(credentials.Text(payload["refresh_token"]), signin.Refresh)
	signin.Type = cmp.Or(credentials.Text(payload["token_type"]), "Bearer")
	signin.Granted = cmp.Or(credentials.Text(payload["scope"]), signin.Granted, signin.Asked)
	signin.Made, signin.Expires, signin.Refused = now, now.Add(life), ""
	return signin
}

// Forgets the sign-in of the profile and stops a sign-in running for it. Whether there was one to forget
func (a *Accounts) SignOut(ctx context.Context, cfg *config.Config) (bool, error) {
	a.Stop(cfg.Profile())
	release, err := locked(ctx, cfg)
	if err != nil {
		return false, err
	}
	defer release()
	path := Path(cfg)
	defer a.files.Forget(path)
	err = os.Remove(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

// Counts a call of the Web API of the profile by how it ended
func (a *Accounts) count(cfg *config.Config, outcome string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tallies[tally{profile: cfg.Profile(), outcome: outcome}]++
}

// One count of calls: the profile, how they ended and how many
type Tally struct {
	Profile, Outcome string
	Calls            int
}

// Calls of the Web API since the process started, by profile and how they ended
func (a *Accounts) Tallies() []Tally {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Tally, 0, len(a.tallies))
	for key, calls := range a.tallies {
		out = append(out, Tally{Profile: key.profile, Outcome: key.outcome, Calls: calls})
	}
	slices.SortFunc(out, func(x, y Tally) int {
		return cmp.Or(strings.Compare(x.Profile, y.Profile), strings.Compare(x.Outcome, y.Outcome))
	})
	return out
}

// Ways a call of the Web API ends, as the tallies and the measures name them
const (
	Ok        = "ok"
	Refusal   = "refused"
	SignedOut = "signed_out"
	Premium   = "premium"
	NoDevice  = "no_device"
	Limited   = "limited"
	Unreached = "failed"
)

// Every way a call ends
var Outcomes = []string{Ok, Refusal, SignedOut, Premium, NoDevice, Limited, Unreached}

// How a call that failed with the error ended
func outcomeOf(err error) string {
	if failure, ok := errors.AsType[*Failure](err); ok {
		return failure.Outcome
	}
	if failure, ok := errors.AsType[*credentials.AuthError](err); ok && failure.Relogin {
		return SignedOut
	}
	return Unreached
}

// Profiles signed in to Spotify among those named, for the measures
func (a *Accounts) Signed(cfg *config.Config, profiles []string) map[string]bool {
	out := make(map[string]bool, len(profiles))
	for _, name := range profiles {
		_, ok := a.Glance(cfg.In(name))
		out[name] = ok
	}
	return out
}

// When the access token of a sign-in expires, as a user reads it
func Expiry(signin Signin) string {
	if signin.Expires.IsZero() {
		return ""
	}
	if until := time.Until(signin.Expires); until > 0 {
		return "in " + strs.Span(until.Round(time.Minute))
	}
	return "expired"
}
