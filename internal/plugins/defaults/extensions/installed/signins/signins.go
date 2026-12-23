// Package signins provides the sign-in flows that a profile's extensions bring for model provider accounts.
// Each flow runs inside the extension and is driven as a provider sign-in flow, so the granted credential is saved in the account and
// not in extension files. Extensions can also renew expiring keys, verify account status, and revoke sessions when accounts are removed.
package signins

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cast"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// kind is the extension protocol identifier for sign-in methods.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.SignInMethod{}) })

const (
	// Timeout for a single extension sign-in step (such as a device code poll).
	stepLimit = 2 * time.Minute
	// Timeouts for browser callback completion and short account operations (renew, check, sign-out).
	browserWait = 10 * time.Minute
	quick       = 30 * time.Second
	// Credentials expiring within this window are renewed before use.
	renewAhead = 5 * time.Minute
	// Error code when the sign-in callback port is already in use.
	busy = "signin_callback_busy"
)

// certs is the per-profile directory for HTTPS sign-in redirect certificates, excluded from backups.
const certs = "signins/certs"

// called is the monitoring event name for extension sign-in calls.
const called = "icebath.extensions.signin.call"

// calls lists the sign-in call operations tracked by metrics.
var calls = []string{"start", "renew", "check", "out"}

type signins struct {
	host     *extensions.Extensions
	config   *config.Config
	measures *monitoring.Registry
	mu       sync.Mutex
	// seen caches extension sign-in state per profile, provider, and account for sign-out on account removal.
	seen map[string]held
}

func Register(cfg *config.Config, accounts *credentials.Registry, providers *provider.Registry, kept *backup.Registry,
	kinds *extensions.Registry, measures *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "sign-in method", Spec: &protocolv1.SignInMethod{}, Grant: "signin",
		Trust:   "Authenticates model provider accounts and can create, refresh, and manage their credentials.",
		Private: true}}})
	s := &signins{host: kinds.Host(), config: cfg, measures: measures, seen: map[string]held{}}
	// Extensions that list a provider under requires_auth send requests signed with the profile's account through it.
	kinds.Register(signer{accounts: accounts, providers: providers})
	accounts.Register(s)
	providers.Register(s)
	kept.Register(s)
	measures.Register(s)
}

// method describes a sign-in method registered by an extension.
type method struct {
	extension *extensions.Extension
	key       string
	spec      *protocolv1.SignInMethod
}

// methods returns all sign-in methods registered by initialized extensions for a profile, sorted by extension name.
func (s *signins) methods(profile string) []method {
	guests := s.host.Known(profile)
	slices.SortFunc(guests, func(a, b *extensions.Guest) int { return strings.Compare(a.Extension().Name, b.Extension().Name) })
	var out []method
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.SignInMethod](guest) {
			out = append(out, method{extension: guest.Extension(), key: item.Key, spec: item.Spec})
		}
	}
	return out
}

// id returns the account-stored identifier combining extension and method names.
func (m method) id() string {
	return m.extension.Name + "/" + cmp.Or(m.spec.GetName(), m.key)
}

// method finds a sign-in method by ID among a profile's extensions.
func (s *signins) method(profile, id string) (method, bool) {
	for _, m := range s.methods(profile) {
		if m.id() == id {
			return m, true
		}
	}
	return method{}, false
}

// SignInsIn returns the sign-in flows that the profile's extensions bring, one for each provider kind a method signs in to. Each is
// started by its extension and method name, since a kind can have several.
func (s *signins) SignInsIn(ctx context.Context, cfg *config.Config) []credentials.SignIn {
	// A profile with nothing started yet gets its extensions started here, so that their sign-in methods are found.
	if len(s.host.Known(cfg.Profile())) == 0 {
		s.host.Settled(ctx, cfg)
	}
	var ways []credentials.SignIn
	for _, m := range s.methods(cfg.Profile()) {
		for _, spec := range m.spec.GetProviders() {
			ways = append(ways, credentials.SignIn{
				Spec:  spec,
				Title: cmp.Or(m.spec.GetTitle(), m.extension.Title()),
				About: cmp.Or(m.spec.GetAbout(), "Sign in with your browser"),
				Type:  credentials.OAuth,
				Name:  m.id(),
				Run:   func(p *credentials.Prompter) (credentials.Signed, error) { return s.signIn(cfg, m, spec, p) },
			})
		}
	}
	return ways
}

// listen starts the flow's loopback HTTP or HTTPS callback listener for the given redirect address, through p so that an address the
// user pastes reaches it. An address on any port must name this computer, as one on a set port must (credentials.ListenOn), so the
// listener never takes requests from another computer.
func listen(p *credentials.Prompter, address, title, certs string) (*credentials.Callback, error) {
	parsed, err := url.Parse(strings.TrimSpace(address))
	if err == nil && parsed.Scheme == "http" && (parsed.Port() == "" || parsed.Port() == "0") {
		host := cmp.Or(parsed.Hostname(), "127.0.0.1")
		if !httpx.Loopback(host) {
			return nil, &credentials.AuthError{Code: "redirect_invalid", Message: fmt.Sprintf("Redirect address %s must point to this "+
				"computer, such as 127.0.0.1, so the browser returns to icebath.", address)}
		}
		return p.Listen(host, 0, cmp.Or(parsed.EscapedPath(), "/"), title, busy)
	}
	return p.ListenOn(address, title, busy, certs)
}

// signIn drives an extension's sign-in method for the provider kind spec, step by step, and returns what the extension granted.
// The extension says what to show and ask, which goes to p, and where to listen for the browser's return, which this side does.
func (s *signins) signIn(cfg *config.Config, m method, spec string, p *credentials.Prompter) (signed credentials.Signed, err error) {
	began := time.Now()
	defer func() { s.told("start", began, err) }()
	guest, err := s.host.Up(cfg, m.extension.Name)
	if err != nil {
		return credentials.Signed{}, err
	}
	title := cmp.Or(m.spec.GetTitle(), m.extension.Title())
	ctx := p.Ctx
	var step protocolv1.SignInStep
	var back *credentials.Callback
	listening := func(redirect string) {
		if p.Listening != nil {
			p.Listening(redirect)
		}
	}
	done := false
	defer func() {
		if back != nil {
			back.Close()
			listening("")
		}
		// An unfinished flow is cancelled in the extension, so that the extension can clean up.
		if !done && step.GetFlow() != "" {
			halt, cancel := context.WithTimeout(context.Background(), quick)
			defer cancel()
			guest.Ask(halt, kind(), m.key, &protocolv1.SignInCancel{Flow: step.GetFlow()}, nil, quick)
		}
	}()
	// The extension is told that the return of its link reaches no loopback listener unless the browser comes back to the flow.
	started := &protocolv1.SignInStart{Provider: spec, Settings: p.Settings, Remote: !p.Browsing()}
	if err := guest.Call(ctx, kind(), m.key, started, &step, stepLimit); err != nil {
		return credentials.Signed{}, err
	}
	state := ""
	for {
		if granted := step.GetGranted(); granted != nil {
			done = true
			return s.granted(m, granted)
		}
		for _, line := range step.GetSay() {
			p.Say("%s", line)
		}
		answer := &protocolv1.SignInAnswer{Flow: step.GetFlow()}
		// The listener a step asks for opens before the step's link shows, so the browser that link sends back, and an address the user
		// pastes, find it open. One the flow opened before closes first, letting go of a port the new one may need.
		if step.GetListen() != "" {
			if back != nil {
				back.Close()
				back = nil
			}
			callback, err := listen(p, step.GetListen(), title, filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(certs)))
			if err != nil {
				return credentials.Signed{}, err
			}
			back, state = callback, step.GetState()
			listening(callback.Redirect)
			p.Tunnel(callback.Redirect)
			answer.Listening = callback.Redirect
		}
		if step.GetLink() != "" || step.GetCode() != "" {
			p.Instructions(step.GetLink(), step.GetCode())
		}
		switch {
		case step.GetListen() != "":
			// The extension is told where the listener listens, and goes on from there.
		case step.GetAsk() != "":
			text, ok := p.Ask(step.GetAsk(), step.GetSecret())
			if !ok {
				return credentials.Signed{}, credentials.ErrCancelled
			}
			answer.Text = text
		case back != nil:
			// The browser comes back to the listener, or the user pastes the address it ended on, which reaches the listener too.
			p.Say("%s", "Waiting for the sign-in to finish in your browser.")
			code, err := back.Wait(ctx, p.Wait(browserWait), state, title)
			back.Close()
			back = nil
			listening("")
			if err != nil {
				return credentials.Signed{}, err
			}
			answer.Code = code
		}
		if err := guest.Call(ctx, kind(), m.key, answer, &step, stepLimit); err != nil {
			return credentials.Signed{}, err
		}
	}
}

// granted builds the account fields from a finished sign-in's grant.
func (s *signins) granted(m method, granted *protocolv1.SignInGranted) (credentials.Signed, error) {
	if strings.TrimSpace(granted.GetApiKey()) == "" {
		return credentials.Signed{}, errors.New("Sign-in succeeded without returning an API key.")
	}
	fields := map[string]any{providerconfig.APIKeyField: granted.GetApiKey(), providerconfig.SignIn: m.id()}
	if kept := granted.GetKept(); len(kept) > 0 {
		data, err := json.Marshal(kept)
		if err != nil {
			return credentials.Signed{}, err
		}
		fields[providerconfig.SignInKept] = string(data)
	}
	if expires := granted.GetExpires(); expires > 0 {
		fields[providerconfig.SignInExpires] = expires
	}
	return credentials.Signed{Fields: fields, Identity: granted.GetIdentity()}, nil
}

// held stores parsed extension sign-in metadata from an account.
type held struct {
	method  string
	key     string
	kept    map[string]string
	expires time.Time
	// Provider spec and settings.
	provider string
	settings map[string]string
	profile  string
}

// held extracts extension sign-in metadata from an account and caches it for sign-out.
func (s *signins) held(account credentials.Account) (held, bool) {
	if account.Name == "" {
		return held{}, false
	}
	id := strings.TrimSpace(account.Fields.GetString(providerconfig.SignIn))
	if id == "" {
		return held{}, false
	}
	out := held{method: id, key: strings.TrimSpace(account.Fields.GetString(providerconfig.APIKeyField)), kept: map[string]string{},
		provider: account.Spec(), settings: map[string]string{}, profile: account.Fields.Profile()}
	json.Unmarshal([]byte(account.Fields.GetString(providerconfig.SignInKept)), &out.kept)
	if ms := cast.ToInt64(account.Fields.Get(providerconfig.SignInExpires)); ms > 0 {
		out.expires = time.UnixMilli(ms)
	}
	for _, name := range account.Provider.Settings.Names() {
		if value := account.Provider.Settings.GetString(name); value != "" {
			out.settings[name] = value
		}
	}
	s.mu.Lock()
	s.seen[out.profile+"|"+account.Provider.ID+"|"+account.Name] = out
	s.mu.Unlock()
	return out, true
}

func (h held) carried() *protocolv1.SignInHeld {
	return &protocolv1.SignInHeld{ApiKey: h.key, Kept: h.kept, Provider: h.provider, Settings: h.settings}
}

// Credential returns the API key, expiration, and auth type for an extension-authenticated account.
func (s *signins) Credential(account credentials.Account) (credentials.Credential, bool) {
	h, ok := s.held(account)
	if !ok || h.key == "" {
		return credentials.Credential{}, false
	}
	return credentials.Credential{APIKey: h.key, Origin: credentials.Saved, Expires: h.expires, Auth: provider.AuthOAuth}, true
}

// Due reports whether an account's credential is close to expiring and supports extension renewal.
func (s *signins) Due(account credentials.Account) bool {
	h, ok := s.held(account)
	if !ok || h.expires.IsZero() || time.Until(h.expires) > renewAhead {
		return false
	}
	m, found := s.method(h.profile, h.method)
	return found && m.spec.GetRenews()
}

// Renew refreshes an expiring account credential through its extension.
func (s *signins) Renew(ctx context.Context, account credentials.Account) (bool, error) {
	h, ok := s.held(account)
	if !ok {
		return false, nil
	}
	m, found := s.method(h.profile, h.method)
	if !found || !m.spec.GetRenews() {
		return false, nil
	}
	var granted protocolv1.SignInGranted
	began := time.Now()
	err := s.call(ctx, h.profile, m, &protocolv1.SignInRenew{Held: h.carried()}, &granted)
	s.told("renew", began, err)
	switch {
	case err != nil:
		return false, credentials.Failed(account.Spec(), "signin_renew_failed", "Extension "+m.extension.Title()+" failed to renew sign-in: "+
			strs.Lower(strs.Full(err.Error())), false, err)
	case granted.GetRefused() != "":
		return false, credentials.Failed(account.Spec(), "signin_refused", "Extension "+m.extension.Title()+" refused to renew sign-in: "+
			strs.Full(granted.GetRefused())+" Sign in again in /providers.", true, nil)
	case strings.TrimSpace(granted.GetApiKey()) == "":
		return false, credentials.Failed(account.Spec(), "signin_renew_empty", "Extension "+m.extension.Title()+" returned an empty key on "+
			"renewal. Sign in again in /providers.", true, nil)
	}
	kept := ""
	if len(granted.GetKept()) > 0 {
		data, err := json.Marshal(granted.GetKept())
		if err != nil {
			return false, err
		}
		kept = string(data)
	}
	return true, account.Rewrite(map[string]any{providerconfig.APIKeyField: granted.GetApiKey(),
		providerconfig.SignInKept: cmp.Or(kept, account.Fields.GetString(providerconfig.SignInKept)), providerconfig.SignInExpires: granted.GetExpires()})
}

// Report returns sign-in metadata and optionally checks live credential status via the extension.
func (s *signins) Report(ctx context.Context, account credentials.Account) ([]credentials.Detail, bool) {
	h, ok := s.held(account)
	if !ok {
		return nil, false
	}
	m, found := s.method(h.profile, h.method)
	details := []credentials.Detail{{Name: "Signed in with", Value: h.method}}
	if found {
		details[0].Value = cmp.Or(m.spec.GetTitle(), m.extension.Title()) + ", from extension " + m.extension.Title()
	}
	if !h.expires.IsZero() {
		details = append(details, credentials.Detail{Name: "Key expires", Value: h.expires.Format(time.DateTime)})
	}
	if !found || !m.spec.GetChecks() || !credentials.Checks(ctx) {
		return details, true
	}
	var checked protocolv1.SignInChecked
	began := time.Now()
	err := s.call(ctx, h.profile, m, &protocolv1.SignInCheck{Held: h.carried()}, &checked)
	s.told("check", began, err)
	if err != nil {
		return append(details, credentials.Detail{Name: "Check", Value: strs.Full(err.Error())}), true
	}
	for _, detail := range checked.GetDetails() {
		details = append(details, credentials.Detail{Name: detail.GetName(), Value: detail.GetValue()})
	}
	if ended := checked.GetEnded(); ended != "" {
		details = append(details, credentials.Detail{Name: "Ended", Value: strs.Full(ended)})
	}
	return details, true
}

// Specs satisfies provider.Registrant without declaring provider kinds so signins receives change notifications.
func (*signins) Specs() []provider.Spec { return nil }

// Follow signs out removed accounts at the provider using cached sign-in metadata.
func (s *signins) Follow(ctx context.Context, cfg *config.Config, change provider.Change) ([]string, error) {
	if change.To != "" {
		return nil, nil
	}
	prefix := cfg.Profile() + "|" + change.Provider + "|"
	var gone []held
	s.mu.Lock()
	for key, h := range s.seen {
		if strings.HasPrefix(key, prefix) && (change.Account == "" || key == prefix+change.Account) {
			gone = append(gone, h)
			delete(s.seen, key)
		}
	}
	s.mu.Unlock()
	var out []string
	for _, h := range gone {
		m, found := s.method(h.profile, h.method)
		if !found || !m.spec.GetSignsOut() {
			continue
		}
		began := time.Now()
		err := s.call(ctx, h.profile, m, &protocolv1.SignInOut{Held: h.carried()}, nil)
		s.told("out", began, err)
		if err == nil {
			out = append(out, "sign-in for "+m.extension.Title()+" ended")
		}
	}
	return out, nil
}

// call invokes an RPC on the extension providing a sign-in method, starting it if stopped.
func (s *signins) call(ctx context.Context, profile string, m method, request, result proto.Message) error {
	guest, err := s.host.Up(s.host.Config(profile), m.extension.Name)
	if err != nil {
		return err
	}
	return guest.Call(ctx, kind(), m.key, request, result, quick)
}

// Keeps excludes local HTTPS redirect certificates from backups.
func (*signins) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{{Path: certs, Kind: backup.Never}}
}

// told records sign-in RPC duration and outcome metrics.
func (s *signins) told(what string, began time.Time, err error) {
	host := s.measures.Host()
	if host == nil {
		return
	}
	event := monitoring.Event{Name: called, Labels: map[string]string{"call": what, "outcome": "ok"},
		Values: map[string]float64{"duration": time.Since(began).Seconds()}}
	if err != nil {
		event.Labels["outcome"], event.Cause = "failed", monitoring.Classify(err.Error())
	}
	host.Tell(event)
}

func (*signins) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: called, About: "Extension sign-in call completed", Severity: monitoring.Info,
		Labels: []monitoring.Label{{Name: "call", Values: calls}, {Name: "outcome", Values: []string{"ok", "failed"}}},
		Values: []string{"duration"}}}
}

func (*signins) Metrics() []monitoring.Metric {
	labels := []monitoring.Label{{Name: "call", Values: calls}, {Name: "outcome", Values: []string{"ok", "failed"}}}
	return []monitoring.Metric{{Name: "icebath.extensions.signin.calls", About: "Total calls to extension sign-in methods", Unit: "{call}",
		Kind: monitoring.Counter, Labels: labels, From: called}}
}
