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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	spotifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Storage paths within a profile directory for Spotify credentials, file lock, and TLS loopback certs
const (
	Folder = "spotify"
	File   = "auth.json"
	lock   = "auth.json.lock"
	Certs  = "loopback"
)

// Auth provider identifier used in credential error reporting
const Provider = "spotify"

// Token refresh skew, fallback lifetime, and file lock timeout
const (
	skew    = 2 * time.Minute
	defLife = time.Hour
	held    = 30 * time.Second
)

// Stored OAuth credentials and user metadata for a profile's Spotify sign-in
type Signin struct {
	ClientID string `json:"client_id"`
	Redirect string `json:"redirect_uri"`
	// Accounts service URL used for initial sign-in and token refresh
	Accounts string `json:"accounts_base_url"`
	// Space-delimited OAuth scopes requested and granted
	Asked   string    `json:"scope"`
	Granted string    `json:"granted_scope"`
	Type    string    `json:"token_type"`
	Access  string    `json:"access_token"`
	Refresh string    `json:"refresh_token"`
	Made    time.Time `json:"obtained_at"`
	Expires time.Time `json:"expires_at"`
	// Authenticated Spotify user ID and display name
	User string `json:"user_id"`
	Name string `json:"display_name"`
	// Fatal token refresh error message requiring a fresh sign-in
	Refused string `json:"refused,omitempty"`
}

// Reports whether the credentials can make Web API calls
func (s Signin) Usable() bool {
	return s.Access != "" && s.Refused == "" && (s.Refresh != "" || time.Now().Before(s.Expires))
}

// Reports whether the access token is missing or near expiration
func (s Signin) due() bool {
	return s.Access == "" || time.Until(s.Expires) < skew
}

// Returns the granted scopes, falling back to the requested scopes
func (s Signin) Scopes() []string {
	return strings.Fields(cmp.Or(s.Granted, s.Asked))
}

// Returns the user's display name, falling back to the Spotify user ID
func (s Signin) Who() string {
	return cmp.Or(strings.TrimSpace(s.Name), s.User)
}

// Cached file read result for a profile's sign-in
type kept struct {
	signin Signin
	found  bool
	err    error
}

// Metric key counting Web API calls per profile and outcome
type tally struct{ profile, outcome string }

// Manages Spotify credentials, active sign-in flows, and Web API metrics across profiles
type Accounts struct {
	config *config.Config
	files  credentials.Files[kept]
	mu     sync.Mutex
	// Active browser sign-in flow per profile
	running map[string]*Signing
	// Web API call counts by profile and outcome since process start
	tallies map[tally]int
}

func New(cfg *config.Config) *Accounts {
	return &Accounts{config: cfg, running: map[string]*Signing{}, tallies: map[tally]int{}}
}

// Returns the Spotify credential folder for cfg's profile
func Dir(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), Folder)
}

// Returns the Spotify credential file path for cfg's profile
func Path(cfg *config.Config) string {
	return filepath.Join(Dir(cfg), File)
}

// Returns unique OAuth scopes configured for cfg, or DefaultScopes if empty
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

// Returns required default scopes missing from signin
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

// Returns granted scopes beyond DefaultScopes
func Beyond(signin Signin) []string {
	var out []string
	for _, scope := range signin.Scopes() {
		if !slices.Contains(spotifyconfig.DefaultScopes, scope) {
			out = append(out, scope)
		}
	}
	return out
}

// Reads and parses credentials at path, returning found=false if missing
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
		return kept{err: fmt.Errorf("The Spotify sign-in in %s can't be read, so sign in to Spotify again with /spotify signin.", path)}
	}
	return kept{signin: signin, found: signin.Access != ""}
}

// Returns cached credentials for cfg's profile, reloading when the file changes
func (a *Accounts) Kept(cfg *config.Config) (Signin, bool, error) {
	path := Path(cfg)
	k := a.files.Read(path, func() kept { return read(path) })
	return k.signin, k.found, k.err
}

// Reports whether cfg's profile currently has usable credentials without refreshing
func (a *Accounts) Glance(cfg *config.Config) (Signin, bool) {
	signin, found, err := a.Kept(cfg)
	return signin, err == nil && found && signin.Usable()
}

// Writes credentials atomically with owner-only permissions
func (a *Accounts) write(cfg *config.Config, signin Signin) error {
	data, err := json.MarshalIndent(signin, "", "  ")
	if err != nil {
		return err
	}
	path := Path(cfg)
	defer a.files.Forget(path)
	return fsx.Write(path, data, 0o600)
}

// Acquires the cross-process advisory file lock for cfg's Spotify credentials
func locked(ctx context.Context, cfg *config.Config) (func(), error) {
	return fsx.Lock(ctx, filepath.Join(Dir(cfg), lock), held)
}

// Returns the AuthError for an unauthenticated profile
func signedOut() error {
	return credentials.Failed(Provider, "signed_out", "This profile is not signed in to Spotify. Sign in to Spotify with /spotify signin first.", true, nil)
}

// Returns the AuthError for credentials rejected on refresh
func refused(why string) error {
	return credentials.Failed(Provider, "refused", strings.TrimSuffix(why, ".")+". Sign in to Spotify again with /spotify signin.", true, nil)
}

// Returns valid credentials for cfg's profile, refreshing under a lock if due or equal to stale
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

// Returns the Spotify accounts base URL for refreshing signin
func accountsOf(cfg *config.Config, signin Signin) string {
	if signin.Accounts != "" {
		return strings.TrimRight(signin.Accounts, "/")
	}
	return accountsBase(cfg)
}

// Returns the configured Spotify accounts base URL
func accountsBase(cfg *config.Config) string {
	return strings.TrimRight(cmp.Or(strings.TrimSpace(cfg.GetString(spotifyconfig.AccountsBase)), spotifyconfig.DefaultAccounts), "/")
}

// Refreshes signin using its refresh token and returns updated credentials
func (a *Accounts) renew(ctx context.Context, cfg *config.Config, signin Signin) (Signin, error) {
	if signin.Refresh == "" {
		return Signin{}, credentials.Failed(Provider, "no_refresh_token", "The Spotify sign-in cannot auto-renew without a refresh token", true, nil)
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {signin.Refresh},
		"client_id": {cmp.Or(signin.ClientID, strings.TrimSpace(cfg.GetString(spotifyconfig.ClientID)))}}
	payload, err := token(ctx, cfg, accountsOf(cfg, signin), form, "renew the sign-in")
	if err != nil {
		return Signin{}, err
	}
	return made(signin, payload), nil
}

// Posts form to the Spotify token endpoint and returns the parsed JSON response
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
		message := fmt.Sprintf("Spotify rejected request to %s (HTTP %d)", what, reply.Status)
		if detail != "" {
			message += ": " + strings.TrimSuffix(detail, ".")
		}
		relogin := reply.Status == http.StatusBadRequest || reply.Status == http.StatusUnauthorized
		failure := credentials.Failed(Provider, cmp.Or(code, "token_refused"), message, relogin, nil)
		if wait, ok := reply.RetryAfter(); ok {
			failure.RetryAfter = wait
		}
		return nil, failure
	}
	if payload == nil || credentials.Text(payload["access_token"]) == "" {
		return nil, credentials.Failed(Provider, "token_invalid", "Spotify responded without an access token when asked to "+what, false, nil)
	}
	return payload, nil
}

// Merges new token response fields into signin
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

// Deletes credentials for cfg's profile and cancels any active sign-in flow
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

// Increments the Web API outcome counter for cfg's profile
func (a *Accounts) count(cfg *config.Config, outcome string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tallies[tally{profile: cfg.Profile(), outcome: outcome}]++
}

// Per-profile count of Web API calls for a single outcome
type Tally struct {
	Profile, Outcome string
	Calls            int
}

// Returns sorted Web API call counts by profile and outcome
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

// Canonical Web API call outcomes used in metrics
const (
	Ok        = "ok"
	Refusal   = "refused"
	SignedOut = "signed_out"
	Premium   = "premium"
	NoDevice  = "no_device"
	Limited   = "limited"
	Unreached = "failed"
)

// All canonical Web API call outcomes
var Outcomes = []string{Ok, Refusal, SignedOut, Premium, NoDevice, Limited, Unreached}

// Maps an error to a canonical outcome label
func outcomeOf(err error) string {
	if failure, ok := errors.AsType[*Failure](err); ok {
		return failure.Outcome
	}
	if failure, ok := errors.AsType[*credentials.AuthError](err); ok && failure.Relogin {
		return SignedOut
	}
	return Unreached
}

// Reports sign-in readiness for each requested profile
func (a *Accounts) Signed(cfg *config.Config, profiles []string) map[string]bool {
	out := make(map[string]bool, len(profiles))
	for _, name := range profiles {
		_, ok := a.Glance(cfg.In(name))
		out[name] = ok
	}
	return out
}

// Formats the remaining lifetime of signin's access token for display
func Expiry(signin Signin) string {
	if signin.Expires.IsZero() {
		return ""
	}
	if until := time.Until(signin.Expires); until > 0 {
		return "in " + strs.Span(until.Round(time.Minute))
	}
	return "expired"
}
