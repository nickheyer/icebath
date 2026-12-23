package extensions

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions/manifests"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// OAuth timings: refresh ahead of expiry, token request timeout, browser wait, keepalive interval, and refresh lock wait.
const (
	oauthAhead     = 2 * time.Minute
	oauthPost      = 10 * time.Second
	oauthBrowser   = 3 * time.Minute
	oauthKeepalive = 10 * time.Second
	oauthLockWait  = 30 * time.Second
)

// ErrSignInNotFound is returned when a sign-in flow ID does not match an active OAuth flow.
var ErrSignInNotFound = errors.New("Sign-in flow is no longer active.")

// oauthFlow is one sign-in waiting for its browser callback or for the address a client pastes.
type oauthFlow struct {
	profile  string
	callback *credentials.Callback
	cancel   context.CancelFunc
}

// oauthFlows holds the sign-ins under way by flow ID, so a client that is not on this computer can complete or cancel one.
type oauthFlows struct {
	mu   sync.Mutex
	byID map[string]*oauthFlow
}

func (f *oauthFlows) add(id string, flow *oauthFlow) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.byID == nil {
		f.byID = map[string]*oauthFlow{}
	}
	f.byID[id] = flow
}

func (f *oauthFlows) remove(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.byID, id)
}

// find returns the flow under id when it belongs to profile.
func (f *oauthFlows) find(profile, id string) (*oauthFlow, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	flow, ok := f.byID[id]
	if !ok || flow.profile != profile {
		return nil, false
	}
	return flow, true
}

// Sign-in states reported for an extension OAuth client.
const (
	SignedIn  = "signed_in"
	SignedOut = "signed_out"
	Revoked   = "revoked"
	Changed   = "changed"
)

var (
	oauthIDPattern   = lazyRegexp(`^[a-z0-9][a-z0-9-]*$`)
	oauthEnvPattern  = lazyRegexp(`^[A-Z][A-Z0-9_]*$`)
	oauthHostPattern = lazyRegexp(`^(?:[a-z0-9](?:[a-z0-9-]*[a-z0-9])?\.)+[a-z](?:[a-z0-9-]*[a-z0-9])?$`)
	// A redirect path starts with a slash and has no empty, "." or ".." segment, which clients and servers rewrite.
	oauthPathPattern = lazyRegexp(`^/[A-Za-z0-9._~/-]*$`)
)

// Token endpoint error codes that mean the grant is gone for good, and those that mean the client itself is refused.
var (
	oauthDead   = []string{"invalid_grant", "unauthorized_client", "access_denied", "invalid_token"}
	oauthClient = []string{"invalid_client", "unauthorized_client", "invalid_scope"}
)

// OAuthClient is one oauth entry of an extension manifest: an OAuth client for a third-party API. It names the variables holding the
// client id and secret, never their values.
type OAuthClient struct {
	ID              string            `yaml:"id"`
	AuthorizeURL    string            `yaml:"authorize_url"`
	TokenURL        string            `yaml:"token_url"`
	Scopes          words             `yaml:"scopes"`
	ClientIDEnv     string            `yaml:"client_id_env"`
	ClientSecretEnv string            `yaml:"client_secret_env"`
	Hosts           words             `yaml:"hosts"`
	AuthorizeParams map[string]string `yaml:"authorize_params"`
	// How the scope list is joined: a space by default, or a comma for providers that want one.
	ScopeSeparator string `yaml:"scope_separator"`
	// Fixed loopback redirect port (0 lets the system pick), path (defaults to /callback), and host (127.0.0.1 or localhost).
	RedirectPort int    `yaml:"redirect_port"`
	RedirectPath string `yaml:"redirect_path"`
	RedirectHost string `yaml:"redirect_host"`
}

// separator returns the scope separator, a space by default.
func (c OAuthClient) separator() string { return cmp.Or(c.ScopeSeparator, " ") }

// path returns the redirect path, /callback by default.
func (c OAuthClient) path() string { return cmp.Or(c.RedirectPath, "/callback") }

// loopback returns the redirect host, 127.0.0.1 by default.
func (c OAuthClient) loopback() string { return cmp.Or(c.RedirectHost, "127.0.0.1") }

// Fingerprint hashes every field of the entry, so a grant is only used with the entry it was made for. A field left at its default is not
// hashed, so declaring a later field explicitly with its default value keeps the grant.
func (c OAuthClient) Fingerprint() string {
	fields := map[string]any{"id": c.ID, "authorize_url": c.AuthorizeURL, "token_url": c.TokenURL, "scopes": []string(c.Scopes),
		"client_id_env": c.ClientIDEnv, "client_secret_env": c.ClientSecretEnv, "hosts": []string(c.Hosts)}
	if len(c.AuthorizeParams) > 0 {
		fields["authorize_params"] = c.AuthorizeParams
	}
	if c.separator() != " " {
		fields["scope_separator"] = c.separator()
	}
	if c.RedirectPort != 0 {
		fields["redirect_port"] = c.RedirectPort
	}
	if c.path() != "/callback" {
		fields["redirect_path"] = c.path()
	}
	if c.loopback() != "127.0.0.1" {
		fields["redirect_host"] = c.loopback()
	}
	encoded, _ := json.Marshal(fields)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

// idpHosts names the hosts of the sign-in page and the token endpoint.
func (c OAuthClient) idpHosts() string {
	var hosts []string
	for _, raw := range []string{c.AuthorizeURL, c.TokenURL} {
		if u, err := url.Parse(raw); err == nil && !slices.Contains(hosts, u.Hostname()) {
			hosts = append(hosts, u.Hostname())
		}
	}
	return strings.Join(hosts, ", ")
}

// hostOf returns the host name of raw, or empty.
func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// urlProblem says what is wrong with an authorize or token URL: it must be absolute https without user info or a fragment.
func urlProblem(where, raw string) string {
	u, err := url.Parse(raw)
	switch {
	case err != nil || !u.IsAbs() || u.Hostname() == "" || u.User != nil || u.Fragment != "":
		return where + " must be an absolute URL without user info or fragment"
	case u.Scheme != "https":
		return where + " must use https"
	}
	if _, err := strconv.Atoi(cmp.Or(u.Port(), "443")); err != nil {
		return where + " has an invalid port"
	}
	return ""
}

// oauthProblems returns one problem per defect of the manifest's oauth block, including client variables the manifest does not declare.
func (m *Manifest) oauthProblems() []string {
	var problems []string
	declared := m.Readable()
	seen := map[string]bool{}
	idPattern := oauthIDPattern()
	envPattern := oauthEnvPattern()
	hostPattern := oauthHostPattern()
	pathPattern := oauthPathPattern()
	for i, c := range m.OAuth {
		where := fmt.Sprintf("oauth[%d]", i)
		add := func(problem string) { problems = append(problems, where+"."+problem) }
		if !idPattern.MatchString(c.ID) {
			add(fmt.Sprintf("id %q must be lowercase letters, digits, and dashes", c.ID))
		} else if seen[c.ID] {
			add(fmt.Sprintf("id %q is declared twice", c.ID))
		}
		seen[c.ID] = true
		for _, problem := range []string{urlProblem("authorize_url", c.AuthorizeURL), urlProblem("token_url", c.TokenURL)} {
			if problem != "" {
				add(problem)
			}
		}
		if len(c.Scopes) == 0 || slices.ContainsFunc(c.Scopes, func(scope string) bool { return strings.TrimSpace(scope) == "" }) {
			add("scopes must be a list of scope names")
		}
		if !envPattern.MatchString(c.ClientIDEnv) {
			add(fmt.Sprintf("client_id_env %q must be an upper-case environment variable name", c.ClientIDEnv))
		}
		if c.ClientSecretEnv != "" && !envPattern.MatchString(c.ClientSecretEnv) {
			add(fmt.Sprintf("client_secret_env %q must be an upper-case environment variable name", c.ClientSecretEnv))
		}
		for _, name := range []string{c.ClientIDEnv, c.ClientSecretEnv} {
			if name != "" && !slices.Contains(declared, name) {
				add(name + " must be declared under needs or optional")
			}
		}
		if len(c.Hosts) == 0 || slices.ContainsFunc(c.Hosts, func(h string) bool { return !hostPattern.MatchString(h) }) {
			add("hosts must list lower-case DNS host names without scheme, port, path, or IP address")
		}
		if c.separator() != " " && c.separator() != "," {
			add("scope_separator must be a space or a comma")
		}
		if c.RedirectPort != 0 && (c.RedirectPort < 1024 || c.RedirectPort > 65535) {
			add("redirect_port must be a port number from 1024 to 65535")
		}
		if p := c.path(); !pathPattern.MatchString(p) || strings.Contains(p, "//") || slices.ContainsFunc(strings.Split(p, "/")[1:],
			func(segment string) bool { return segment == "." || segment == ".." }) {
			add("redirect_path must be a URL path starting with / with no empty, . or .. segments")
		}
		if c.loopback() != "127.0.0.1" && c.loopback() != "localhost" {
			add("redirect_host must be 127.0.0.1 or localhost")
		}
		if slices.Contains(m.RequiresAuth, c.ID) {
			add(fmt.Sprintf("id %q is also listed under requires_auth; pick another id", c.ID))
		}
	}
	return problems
}

// domainOf returns host's registered domain, roughly: a two-letter country suffix under a short second level keeps three labels.
func domainOf(host string) string {
	labels := strings.Split(host, ".")
	keep := 2
	if len(labels) > 2 && len(labels[len(labels)-1]) == 2 && len(labels[len(labels)-2]) <= 3 {
		keep = 3
	}
	return strings.Join(labels[max(len(labels)-keep, 0):], ".")
}

// oauthFindings warns a reviewer about an OAuth host that shares no domain with the sign-in provider (does the provider own it?) and about
// extension files that name a declared token URL, since icebath refreshes the grant and the extension should never call it.
func oauthFindings(dir string, m *Manifest, add func(file string, line int, level manifests.Level, format string, args ...any)) {
	var urls []string
	for _, c := range m.OAuth {
		owners := []string{domainOf(hostOf(c.AuthorizeURL)), domainOf(hostOf(c.TokenURL))}
		for _, h := range c.Hosts {
			if !slices.Contains(owners, domainOf(h)) {
				add(ManifestFile, 0, manifests.Warned, "OAuth client %s sends its token to %s, which shares no domain with %s. Check that the "+
					"provider owns it.", c.ID, h, c.idpHosts())
			}
		}
		if !slices.Contains(urls, c.TokenURL) {
			urls = append(urls, c.TokenURL)
		}
	}
	if len(urls) == 0 {
		return
	}
	filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil || info.Size() > 4<<20 {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		for _, u := range urls {
			if strings.Contains(string(data), u) {
				add(filepath.ToSlash(rel), 0, manifests.Warned, "%s names the token URL %s; icebath refreshes the grant, so the extension should "+
					"not call it.", filepath.ToSlash(rel), u)
			}
		}
		return nil
	})
}

// oauthSurface returns one line per OAuth client for the consent comparison on update: a new client, or a changed sign-in host, token
// host, API hosts, or scopes shows up as new. Any other change only alters the fingerprint, so the user signs in again.
func (m *Manifest) oauthSurface() []string {
	var out []string
	for _, c := range m.OAuth {
		out = append(out, c.ID+" ("+c.idpHosts()+" -> "+strings.Join(c.Hosts, ", ")+"; "+strings.Join(c.Scopes, " ")+")")
	}
	slices.Sort(out)
	return out
}

// client returns the manifest's OAuth client id.
func (m *Manifest) client(id string) (OAuthClient, bool) {
	i := slices.IndexFunc(m.OAuth, func(c OAuthClient) bool { return c.ID == id })
	if i < 0 {
		return OAuthClient{}, false
	}
	return m.OAuth[i], true
}

// grant is a stored OAuth grant of one extension client.
type grant struct {
	Access      string    `json:"access_token,omitempty"`
	Refresh     string    `json:"refresh_token,omitempty"`
	Expires     time.Time `json:"expires,omitzero"`
	Fingerprint string    `json:"fingerprint"`
	// Dead holds the token endpoint code that ended the grant; no token is kept after it.
	Dead string `json:"dead,omitempty"`
}

// grantsFile returns the store of extension name's OAuth grants in cfg's profile.
func grantsFile(cfg *config.Config, name string) string {
	return filepath.Join(stateFolder(cfg, name), "oauth.json")
}

// SignInState is the state of an extension OAuth client's stored grant.
type SignInState struct {
	Extension, ID            string
	AuthorizeHost, TokenHost string
	Hosts, Scopes            []string
	// State is SignedIn, SignedOut, Revoked, or Changed; Detail says why a grant cannot be used.
	State, Detail string
	Expires       time.Time
}

// stateOf reports the state of e's client c from its stored grant.
func stateOf(e *Extension, c OAuthClient, g *grant) SignInState {
	out := SignInState{Extension: e.Name, ID: c.ID, AuthorizeHost: hostOf(c.AuthorizeURL), TokenHost: hostOf(c.TokenURL), Hosts: c.Hosts,
		Scopes: c.Scopes}
	_, err := grantUsable(e, c, g)
	switch {
	case g == nil:
		out.State = SignedOut
	case g.Dead != "":
		out.State = Revoked
	case g.Fingerprint != c.Fingerprint():
		out.State = Changed
	default:
		out.State, out.Expires = SignedIn, g.Expires
	}
	if err != nil {
		out.Detail = err.Error()
	}
	return out
}

// signInHint tells how to sign in to c: the slash command, from an icebath client.
func signInHint(e *Extension, c OAuthClient) string {
	return "Run /extensions signin " + e.Name + ":" + c.ID + " from your icebath client."
}

// grantUsable returns g when it can be used for c, or the error that tells the user to sign in again.
func grantUsable(e *Extension, c OAuthClient, g *grant) (*grant, error) {
	switch {
	case g == nil:
		return nil, fmt.Errorf("Not signed in to %s for %s in this profile. %s", c.ID, e.Title(), signInHint(e, c))
	case g.Dead != "":
		return nil, fmt.Errorf("The %s sign-in for %s was revoked (%s). %s", c.ID, e.Title(), g.Dead, signInHint(e, c))
	case g.Fingerprint != c.Fingerprint():
		return nil, fmt.Errorf("%s changed its %s sign-in since you signed in. %s", e.Title(), c.ID, signInHint(e, c))
	}
	return g, nil
}

// signInClient returns installed extension name and its OAuth client id.
func (h *Extensions) signInClient(cfg *config.Config, name, id string) (*Extension, OAuthClient, error) {
	e, ok := h.Extension(cfg, name)
	if !ok || e.Manifest == nil {
		return nil, OAuthClient{}, fmt.Errorf("Extension %s is not installed in this profile.", name)
	}
	c, ok := e.Manifest.client(id)
	if !ok {
		return nil, OAuthClient{}, fmt.Errorf("%s declares no OAuth client named %s.", e.Title(), id)
	}
	return e, c, nil
}

// readGrant returns the stored grant of e's client id, or nil.
func readGrant(cfg *config.Config, e *Extension, id string) *grant {
	grants, err := fsx.ReadJSON[map[string]grant](grantsFile(cfg, e.Name))
	if err != nil {
		return nil
	}
	if g, ok := grants[id]; ok {
		return &g
	}
	return nil
}

// writeGrant replaces the stored grant of extension name's client id, removing it when g is nil.
func writeGrant(cfg *config.Config, name, id string, g *grant) error {
	return fsx.UpdateJSON(grantsFile(cfg, name), 0o600, func(grants *map[string]grant) error {
		if *grants == nil {
			*grants = map[string]grant{}
		}
		if g == nil {
			delete(*grants, id)
			return nil
		}
		(*grants)[id] = *g
		return nil
	})
}

// SignIns lists the OAuth clients cfg's installed extensions declare (only extension's when set) with the state of each grant.
func (h *Extensions) SignIns(cfg *config.Config, extension string) ([]SignInState, error) {
	if extension != "" {
		if _, ok := h.Extension(cfg, extension); !ok {
			return nil, fmt.Errorf("Extension %s is not installed in this profile.", extension)
		}
	}
	var out []SignInState
	for _, e := range h.Installed(cfg) {
		if e.Manifest == nil || extension != "" && e.Name != extension {
			continue
		}
		for _, c := range e.Manifest.OAuth {
			out = append(out, stateOf(e, c, readGrant(cfg, e, c.ID)))
		}
	}
	return out, nil
}

// VariableOwner is implemented by registrants that read secrets from environment variables outside the settings icebath declares (model
// provider keys, say), so an extension's OAuth client can never name one of them.
type VariableOwner interface {
	OwnsVariable(cfg *config.Config, name string) bool
}

// ownedVariable reports whether icebath itself reads variable name: for one of its settings or their table fields (a chat app secret,
// say), or through a VariableOwner (a model provider key). An extension client may never name one, or a manifest could have icebath send
// that secret to a token endpoint it chose.
func (h *Extensions) ownedVariable(cfg *config.Config, name string) bool {
	named := func(env string) bool { return strings.EqualFold(env, name) }
	for _, section := range cfg.Sections() {
		// Extensions' own settings sections name variables the extensions read themselves, not icebath.
		if section.Into == extensionsconfig.Key {
			continue
		}
		for _, setting := range section.Settings {
			if slices.ContainsFunc(setting.Env, named) {
				return true
			}
			if setting.Entry != nil && slices.ContainsFunc(setting.Entry.Fields, func(field config.Setting) bool {
				return slices.ContainsFunc(field.Env, named)
			}) {
				return true
			}
		}
	}
	return slices.ContainsFunc(every[VariableOwner](&h.Registry), func(owner VariableOwner) bool { return owner.OwnsVariable(cfg, name) })
}

// clientValue reads the value of a client variable from the profile.
func (h *Extensions) clientValue(cfg *config.Config, e *Extension, name string) (string, error) {
	if h.ownedVariable(cfg, name) {
		return "", fmt.Errorf("%s names %s, a variable icebath uses itself, for its OAuth client. Its author must declare the extension's own.",
			e.Title(), name)
	}
	value, _ := cfg.LookupEnv(name)
	if value = strings.TrimSpace(value); value == "" {
		return "", fmt.Errorf("%s is not set. Add it to this profile's keys; %s declares it for its OAuth client.", name, e.Title())
	}
	return value, nil
}

// tokenPost posts fields to c's token endpoint with the client credentials read right before the request, never following a redirect,
// and returns the token fields. Errors keep the OAuth error code and never echo the response body.
func (h *Extensions) tokenPost(ctx context.Context, cfg *config.Config, e *Extension, c OAuthClient, fields url.Values) (*grant, error) {
	id, err := h.clientValue(cfg, e, c.ClientIDEnv)
	if err != nil {
		return nil, err
	}
	fields.Set("client_id", id)
	if c.ClientSecretEnv != "" {
		secret, err := h.clientValue(cfg, e, c.ClientSecretEnv)
		if err != nil {
			return nil, err
		}
		fields.Set("client_secret", secret)
	}
	client := credentials.Client(cfg.Getenv, oauthPost)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	reply, err := credentials.PostForm(ctx, client, c.TokenURL, fields, map[string]string{"Accept": "application/json"})
	if err != nil {
		return nil, fmt.Errorf("The %s token request failed. Check the connection and try again.", c.ID)
	}
	payload, _ := reply.JSON()
	if reply.Status < 200 || reply.Status >= 300 {
		code := strings.TrimSpace(credentials.Text(payload["error"]))
		if slices.Contains(oauthDead, code) || slices.Contains(oauthClient, code) {
			return nil, &Refusal{Code: code, Detail: fmt.Sprintf("The %s token endpoint refused the request (HTTP %d, %s).", c.ID, reply.Status, code)}
		}
		return nil, fmt.Errorf("The %s token endpoint failed with HTTP %d.", c.ID, reply.Status)
	}
	access := strings.TrimSpace(credentials.Text(payload["access_token"]))
	if access == "" {
		return nil, fmt.Errorf("The %s token endpoint answered without an access token.", c.ID)
	}
	out := &grant{Access: access, Refresh: strings.TrimSpace(credentials.Text(payload["refresh_token"])), Fingerprint: c.Fingerprint()}
	if seconds := lifetime(payload["expires_in"]); seconds > 0 {
		out.Expires = time.Now().Add(time.Duration(seconds * float64(time.Second)))
	}
	if fields.Get("grant_type") == "authorization_code" {
		if granted := strings.TrimSpace(credentials.Text(payload["scope"])); granted != "" {
			split := strings.Fields
			if c.separator() == "," {
				split = func(text string) []string {
					return strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' })
				}
			}
			var missing []string
			for _, scope := range c.Scopes {
				if !slices.Contains(split(granted), scope) {
					missing = append(missing, scope)
				}
			}
			if len(missing) > 0 {
				return nil, fmt.Errorf("Not every permission was granted, so nothing was saved. Missing: %s.", strings.Join(missing, ", "))
			}
		}
	}
	return out, nil
}

type oauthWait struct {
	code string
	err  error
}

// SignIn runs the browser sign-in for extension's OAuth client id. It starts a loopback callback listener, registers the flow so
// remote clients can complete or cancel it by flow ID, calls open with the sign-in details, emits periodic keepalives while waiting
// when keepalive is non-nil, exchanges the code with PKCE, and stores the grant with the manifest entry fingerprint.
func (h *Extensions) SignIn(ctx context.Context, cfg *config.Config, extension, id string, remote bool,
	open func(flowID, address, redirectURI, text string) error, keepalive func() error) (SignInState, error) {
	e, c, err := h.signInClient(cfg, extension, id)
	if err != nil {
		return SignInState{}, err
	}
	clientID, err := h.clientValue(cfg, e, c.ClientIDEnv)
	if err != nil {
		return SignInState{}, err
	}
	if c.ClientSecretEnv != "" {
		if _, err := h.clientValue(cfg, e, c.ClientSecretEnv); err != nil {
			return SignInState{}, err
		}
	}
	callback, err := credentials.Listen(c.loopback(), c.RedirectPort, c.path(), e.Title(), "signin_callback_busy")
	if err != nil {
		return SignInState{}, err
	}
	redirect, err := url.Parse(callback.Redirect)
	if err != nil {
		callback.Close()
		return SignInState{}, err
	}
	redirect.Host = net.JoinHostPort(c.loopback(), redirect.Port())
	verifier, challenge := credentials.PKCE(64)
	state := strs.Random(24)
	// The listener refuses a return or a pasted address with another sign-in's state, or none, from before the link leaves the server.
	callback.Expect(state)
	address, _ := url.Parse(c.AuthorizeURL)
	query := address.Query()
	for _, key := range slices.Sorted(maps.Keys(c.AuthorizeParams)) {
		query.Set(key, c.AuthorizeParams[key])
	}
	query.Set("response_type", "code")
	query.Set("client_id", clientID)
	query.Set("redirect_uri", redirect.String())
	query.Set("scope", strings.Join(c.Scopes, c.separator()))
	query.Set("state", state)
	query.Set("code_challenge", challenge)
	query.Set("code_challenge_method", "S256")
	address.RawQuery = query.Encode()
	secret := ""
	if c.ClientSecretEnv != "" {
		secret = " and the client secret"
	}
	text := fmt.Sprintf("%s signs in to %s at %s. The sign-in code%s go to %s. The token is sent only to %s.", e.Title(), c.ID,
		hostOf(c.AuthorizeURL), secret, hostOf(c.TokenURL), strings.Join(c.Hosts, ", "))
	if remote {
		text += " Open the link in your browser, then paste the final callback URL from the address bar to finish signing in."
	}
	flowCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if h.ctx != nil {
		stopHost := context.AfterFunc(h.ctx, cancel)
		defer stopHost()
	}
	flowID := strs.Random(16)
	h.signIns.add(flowID, &oauthFlow{profile: cfg.Profile(), callback: callback, cancel: cancel})
	defer h.signIns.remove(flowID)
	if err := open(flowID, address.String(), redirect.String(), text); err != nil {
		callback.Close()
		return SignInState{}, err
	}
	waited := make(chan oauthWait, 1)
	go func() {
		code, err := callback.Wait(flowCtx, oauthBrowser, state, e.Name+":"+c.ID)
		waited <- oauthWait{code: code, err: err}
	}()
	var got oauthWait
	if keepalive == nil {
		got = <-waited
	} else {
		ticker := time.NewTicker(oauthKeepalive)
		defer ticker.Stop()
	waiting:
		for {
			select {
			case got = <-waited:
				break waiting
			case <-ticker.C:
				if err := keepalive(); err != nil {
					cancel()
					<-waited
					return SignInState{}, err
				}
			}
		}
	}
	if got.err != nil {
		return SignInState{}, got.err
	}
	g, err := h.tokenPost(flowCtx, cfg, e, c, url.Values{"grant_type": {"authorization_code"}, "code": {got.code},
		"redirect_uri": {redirect.String()}, "code_verifier": {verifier}})
	if err != nil {
		return SignInState{}, cancelledOr(flowCtx, err)
	}
	// The new grant is written under the refresh lock, so a refresh of the old grant still in flight cannot overwrite it.
	release, err := fsx.Lock(flowCtx, grantsFile(cfg, e.Name)+".refresh", oauthLockWait)
	if err != nil {
		return SignInState{}, cancelledOr(flowCtx, err)
	}
	defer release()
	if err := writeGrant(cfg, e.Name, c.ID, g); err != nil {
		return SignInState{}, err
	}
	return stateOf(e, c, g), nil
}

// cancelledOr returns err, or the cancellation behind it when flow ended meanwhile: a sign-in cancelled while it exchanges its code or
// waits for the refresh lock fails that step, and it ends as the cancellation it is, not as a failed token request.
func cancelledOr(flow context.Context, err error) error {
	if flow.Err() != nil {
		return errors.Join(credentials.ErrCancelled, flow.Err())
	}
	return err
}

// CompleteSignIn delivers a pasted callback URL or query string to an active extension OAuth sign-in flow.
func (h *Extensions) CompleteSignIn(profile, flowID, pasted string) error {
	flow, ok := h.signIns.find(profile, strings.TrimSpace(flowID))
	if !ok {
		return ErrSignInNotFound
	}
	return flow.callback.Deliver(pasted)
}

// CancelSignIn cancels an active extension OAuth sign-in flow and reports whether a matching flow was found.
func (h *Extensions) CancelSignIn(profile, flowID string) bool {
	flow, ok := h.signIns.find(profile, strings.TrimSpace(flowID))
	if !ok {
		return false
	}
	flow.cancel()
	return true
}

// RefreshSignIn rotates the stored grant of extension's OAuth client id now.
func (h *Extensions) RefreshSignIn(ctx context.Context, cfg *config.Config, extension, id string) (SignInState, error) {
	e, c, err := h.signInClient(cfg, extension, id)
	if err != nil {
		return SignInState{}, err
	}
	release, err := fsx.Lock(ctx, grantsFile(cfg, e.Name)+".refresh", oauthLockWait)
	if err != nil {
		return SignInState{}, err
	}
	defer release()
	g, err := grantUsable(e, c, readGrant(cfg, e, c.ID))
	if err != nil {
		return SignInState{}, err
	}
	if _, err := h.refresh(ctx, cfg, e, c, g); err != nil {
		return SignInState{}, err
	}
	return stateOf(e, c, readGrant(cfg, e, c.ID)), nil
}

// SignOut removes the stored grant of extension's OAuth client id. It needs no valid declaration, so a broken manifest can still be signed
// out of.
func (h *Extensions) SignOut(ctx context.Context, cfg *config.Config, extension, id string) (SignInState, error) {
	e, ok := h.Extension(cfg, extension)
	if !ok {
		return SignInState{}, fmt.Errorf("Extension %s is not installed in this profile.", extension)
	}
	// Removing the grant under the refresh lock means a refresh in flight finishes first and cannot write the grant back afterwards.
	release, err := fsx.Lock(ctx, grantsFile(cfg, e.Name)+".refresh", oauthLockWait)
	if err != nil {
		return SignInState{}, err
	}
	defer release()
	if err := writeGrant(cfg, e.Name, id, nil); err != nil {
		return SignInState{}, err
	}
	if e.Manifest != nil {
		if c, ok := e.Manifest.client(id); ok {
			return stateOf(e, c, nil), nil
		}
	}
	return SignInState{Extension: e.Name, ID: id, State: SignedOut}, nil
}

// refresh spends g's refresh token for a new grant; the caller holds the refresh lock, so a peer waits instead of spending the same token,
// and a sign-out cannot be undone by a refresh in flight. A grant the endpoint declares dead is kept only as its code.
func (h *Extensions) refresh(ctx context.Context, cfg *config.Config, e *Extension, c OAuthClient, g *grant) (string, error) {
	if g.Refresh == "" {
		return "", fmt.Errorf("The %s sign-in for %s cannot be refreshed. %s", c.ID, e.Title(), signInHint(e, c))
	}
	fresh, err := h.tokenPost(ctx, cfg, e, c, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {g.Refresh}})
	if refusal, ok := errors.AsType[*Refusal](err); ok && slices.Contains(oauthDead, refusal.Code) {
		if err := writeGrant(cfg, e.Name, c.ID, &grant{Dead: refusal.Code, Fingerprint: g.Fingerprint}); err != nil {
			log.Warn().Str("extension", e.Name).Str("client", c.ID).Err(err).Msg("Failed to record a revoked extension sign-in")
		}
		return "", fmt.Errorf("The %s sign-in for %s was revoked (%s). %s", c.ID, e.Title(), refusal.Code, signInHint(e, c))
	}
	if err != nil {
		return "", err
	}
	if fresh.Refresh == "" {
		fresh.Refresh = g.Refresh
	}
	if err := writeGrant(cfg, e.Name, c.ID, fresh); err != nil {
		return "", err
	}
	return fresh.Access, nil
}

// liveToken returns g's access token when it has not expired within oauthAhead.
func liveToken(g *grant) string {
	if g.Access == "" || !g.Expires.IsZero() && time.Until(g.Expires) <= oauthAhead {
		return ""
	}
	return g.Access
}

// bearer returns a live access token for e's client c. Reading takes no lock; a refresh re-reads under the lock, because a peer may have
// rotated the grant meanwhile.
func (h *Extensions) bearer(ctx context.Context, cfg *config.Config, e *Extension, c OAuthClient) (string, error) {
	g, err := grantUsable(e, c, readGrant(cfg, e, c.ID))
	if err != nil {
		return "", err
	}
	if token := liveToken(g); token != "" {
		return token, nil
	}
	release, err := fsx.Lock(ctx, grantsFile(cfg, e.Name)+".refresh", oauthLockWait)
	if err != nil {
		return "", err
	}
	defer release()
	if g, err = grantUsable(e, c, readGrant(cfg, e, c.ID)); err != nil {
		return "", err
	}
	if token := liveToken(g); token != "" {
		return token, nil
	}
	return h.refresh(ctx, cfg, e, c, g)
}

// lifetime reads a token lifetime in seconds that an endpoint sent as a JSON number or a numeric string.
func lifetime(value any) float64 {
	switch v := value.(type) {
	case float64:
		return v
	case string:
		seconds, _ := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return seconds
	}
	return 0
}
