// Package proxy runs the sign-in proxy: a local OpenAI-compatible address that forwards each request to an upstream provider with the
// operator's provider sign-in attached, so other apps on this computer can use that sign-in with any key. Provider plugins offer the
// upstreams through Registrant.
package proxy

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	proxyconfig "github.com/lotekrelay/icebath/v2/internal/proxy/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// How often listeners are reconciled with the profiles this process runs, and how long a closing listener waits for open requests.
const (
	keepEvery    = 5 * time.Second
	shutdownWait = 5 * time.Second
)

// Upstream is a provider sign-in the proxy can forward requests to.
type Upstream struct {
	// Name chooses the upstream in settings and in /signin-proxy.
	Name string
	// Title and About describe the upstream in settings and status.
	Title, About string
	// Provider is the provider type whose accounts sign forwarded requests, and Auth the kind of account sign-in they use.
	Provider string
	Auth     provider.AuthKind
	// Paths lists the request paths under /v1 that are forwarded, such as /chat/completions.
	Paths []string
}

// Registrant offers upstreams the proxy can forward to.
type Registrant interface {
	Upstreams() []Upstream
}

type Registry struct {
	registrants []Registrant
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Upstreams returns the registered upstreams in registration order, keeping the first upstream for each name.
func (r *Registry) Upstreams() []Upstream {
	var out []Upstream
	for _, registrant := range r.registrants {
		for _, upstream := range registrant.Upstreams() {
			if upstream.Name != "" && !slices.ContainsFunc(out, func(held Upstream) bool { return held.Name == upstream.Name }) {
				out = append(out, upstream)
			}
		}
	}
	return out
}

// Upstream returns the registered upstream called name.
func (r *Registry) Upstream(name string) (Upstream, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, upstream := range r.Upstreams() {
		if upstream.Name == name {
			return upstream, true
		}
	}
	return Upstream{}, false
}

// Proxy runs one sign-in proxy listener for each profile this process runs that turned the proxy on.
type Proxy struct {
	Registry
	config      *config.Config
	providers   *provider.Registry
	credentials *credentials.Registry
	host        *runner.Runner

	mu    sync.Mutex
	keyMu sync.Mutex
	// Open listeners and the reason each profile's proxy cannot serve, by profile.
	listening map[string]*listener
	problems  map[string]string
}

// listener is one profile's open proxy server.
type listener struct {
	server   *http.Server
	client   *http.Client
	address  string
	bound    string
	key      string
	upstream string
	release  func()
}

func New(cfg *config.Config, providers *provider.Registry, accounts *credentials.Registry, host *runner.Runner) *Proxy {
	p := &Proxy{config: cfg, providers: providers, credentials: accounts, host: host, listening: map[string]*listener{},
		problems: map[string]string{}}
	proxyconfig.Register(cfg, p.options)
	return p
}

// options lists the registered upstreams as setting choices.
func (p *Proxy) options() []config.Option {
	var out []config.Option
	for _, upstream := range p.Upstreams() {
		out = append(out, config.Option{Value: upstream.Name, Title: upstream.Title, About: upstream.About})
	}
	return out
}

// Sources returns nil because the proxy starts no agent runs.
func (p *Proxy) Sources() []runner.Source { return nil }

// Service describes the proxy to the runner, which starts, stops and reports it through /services.
func (p *Proxy) Service() runner.Service {
	return runner.Service{Name: proxyconfig.Name, Title: "Sign-in proxy",
		About: "Lets apps on this computer use a provider sign-in through a local OpenAI-compatible address", Limit: 2 * shutdownWait,
		Claims: true}
}

// Start keeps a listener open for each profile this process runs that turned the proxy on, until ctx ends.
func (p *Proxy) Start(ctx context.Context, _ *runner.Runner) error {
	defer p.closeAll()
	changed := make(chan struct{}, 1)
	stop := p.config.Follow(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	defer stop()
	for {
		p.keep()
		// Settings changes apply at once, and the profiles this process runs are read again on every tick.
		timer := time.NewTimer(keepEvery)
		select {
		case <-ctx.Done():
		case <-changed:
		case <-timer.C:
		}
		timer.Stop()
		if ctx.Err() != nil {
			return nil
		}
	}
}

// Unready returns why a profile's proxy cannot serve, or "" when every proxy that is on serves.
func (p *Proxy) Unready() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var problems []string
	for _, profile := range slices.Sorted(maps.Keys(p.problems)) {
		problems = append(problems, p.problems[profile])
	}
	return strings.Join(problems, " ")
}

// Stop closes the profile's listener before its folder moves or is deleted.
func (p *Proxy) Stop(profile string) error {
	p.mu.Lock()
	held := p.listening[profile]
	delete(p.listening, profile)
	delete(p.problems, profile)
	p.mu.Unlock()
	if held != nil {
		held.close()
	}
	return nil
}

// Delete stops any listener for a deleted profile.
func (p *Proxy) Delete(profile string) error {
	return p.Stop(profile)
}

// addresses returns the listen address with variables expanded and as written in settings.
func addresses(cfg *config.Config) (string, string) {
	return strings.TrimSpace(cfg.GetString(proxyconfig.Address)), strings.TrimSpace(cast.ToString(cfg.Written(proxyconfig.Address)))
}

// Loopback reports whether address listens only on this computer.
func Loopback(address string) bool {
	host, _, err := net.SplitHostPort(address)
	return err == nil && httpx.Loopback(host)
}

// lockPath returns the lock file that keeps one icebath process serving the profile's proxy.
func lockPath(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), proxyconfig.Folder, "listen.lock")
}

// keep opens a listener for each profile this process runs with the proxy on, and closes listeners that are off, moved to another
// address or switched to another upstream.
func (p *Proxy) keep() {
	wanted := map[string]Upstream{}
	problems := map[string]string{}
	for _, profile := range p.host.Scheduled() {
		cfg := p.config.In(profile)
		if !cfg.GetBool(proxyconfig.Enabled) {
			continue
		}
		upstream, problem := p.chosen(cfg)
		if problem != "" {
			problems[profile] = problem
			continue
		}
		wanted[profile] = upstream
	}
	// Listeners that are off, moved or switched close first, so the profile's new listener can take the lock and the address.
	p.mu.Lock()
	var closing []*listener
	for profile, held := range p.listening {
		address, _ := addresses(p.config.In(profile))
		if upstream, ok := wanted[profile]; !ok || held.address != address || held.upstream != upstream.Name {
			closing = append(closing, held)
			delete(p.listening, profile)
		}
	}
	p.mu.Unlock()
	for _, held := range closing {
		held.close()
	}
	for profile, upstream := range wanted {
		cfg := p.config.In(profile)
		if problem := p.open(cfg, upstream); problem != "" {
			problems[profile] = problem
			continue
		}
		if !p.ready(cfg, upstream) {
			problems[profile] = fmt.Sprintf("The sign-in proxy of %s has no ready %s sign-in. Sign in to %s in /providers.", profile,
				upstream.Title, p.label(upstream))
		}
	}
	p.mu.Lock()
	p.problems = problems
	p.mu.Unlock()
}

// chosen returns the upstream the profile's settings choose. Automatic picks the first upstream with a ready sign-in, or the first
// upstream when none is ready yet, so the proxy listens and says what it waits for.
func (p *Proxy) chosen(cfg *config.Config) (Upstream, string) {
	upstreams := p.Upstreams()
	if len(upstreams) == 0 {
		return Upstream{}, "No provider offers a sign-in the sign-in proxy can use."
	}
	name := strings.ToLower(strings.TrimSpace(cfg.GetString(proxyconfig.Upstream)))
	if name == "" || name == proxyconfig.Automatic {
		for _, upstream := range upstreams {
			if p.ready(cfg, upstream) {
				return upstream, ""
			}
		}
		return upstreams[0], ""
	}
	if upstream, ok := p.Upstream(name); ok {
		return upstream, ""
	}
	return Upstream{}, fmt.Sprintf("The sign-in proxy of %s names the upstream %q, which this icebath does not offer. Choose another "+
		"under Sign-in proxy in settings.", cfg.Profile(), name)
}

// ready reports, without network access, whether the profile holds a sign-in the upstream can use.
func (p *Proxy) ready(cfg *config.Config, upstream Upstream) bool {
	return p.credentials.OffersAuth(p.providers, cfg, upstream.Provider, upstream.Auth)
}

// label returns the display name of the upstream's provider.
func (p *Proxy) label(upstream Upstream) string {
	if spec, ok := p.providers.Spec(upstream.Provider); ok {
		return cmp.Or(spec.DisplayName, spec.Name)
	}
	return upstream.Title
}

// open starts the profile's listener for upstream unless one already serves it, returning why it could not.
func (p *Proxy) open(cfg *config.Config, upstream Upstream) string {
	profile := cfg.Profile()
	address, written := addresses(cfg)
	p.mu.Lock()
	held := p.listening[profile]
	p.mu.Unlock()
	if held != nil && held.address == address && held.upstream == upstream.Name {
		return ""
	}
	release, free, err := fsx.TryLock(lockPath(cfg))
	if err != nil {
		return fmt.Sprintf("The sign-in proxy of %s could not take its lock: %v.", profile, strings.TrimSuffix(err.Error(), "."))
	}
	if !free {
		// Another icebath process serves this profile's proxy.
		return ""
	}
	taken, err := net.Listen("tcp", address)
	if err != nil {
		release()
		return fmt.Sprintf("The sign-in proxy of %s could not listen on %s: %s. Choose another Address under Sign-in proxy in settings.",
			profile, written, strings.TrimSuffix(httpx.Unaddressed(err).Error(), "."))
	}
	bound := taken.Addr().String()
	g := guarding(address)
	g.local = Loopback(bound)
	if host, _, err := net.SplitHostPort(bound); err == nil {
		boundHost := canonical(strings.Trim(host, "[]"))
		if boundHost != "" && !slices.Contains(g.allowed, boundHost) {
			g.allowed = append(g.allowed, boundHost)
		}
	}
	var key string
	if !g.local {
		var keyErr error
		if key, keyErr = p.ensureKey(cfg); keyErr != nil {
			taken.Close()
			release()
			return fmt.Sprintf("The sign-in proxy for %s could not save its access key: %s.", profile,
				strings.TrimSuffix(keyErr.Error(), "."))
		}
	}
	client := upstreamClient(cfg)
	handler := &gate{title: upstream.Title, paths: upstream.Paths, guard: g, accessKey: key, client: client, kinds: p.providers,
		route: p.router(cfg, upstream), ready: func() bool { return p.ready(cfg, upstream) }}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: headerWait}
	opened := &listener{server: server, client: client, address: address, bound: bound, key: key, upstream: upstream.Name, release: release}
	p.mu.Lock()
	p.listening[profile] = opened
	p.mu.Unlock()
	log.Info().Str("profile", profile).Str("address", bound).Str("upstream", upstream.Name).Msg("Sign-in proxy listening")
	go func() {
		err := accepting(server, taken)
		if errors.Is(err, http.ErrServerClosed) {
			return
		}
		// Whoever takes the listener out of the map closes it, so it closes once.
		p.mu.Lock()
		owned := p.listening[profile] == opened
		if owned {
			delete(p.listening, profile)
			p.problems[profile] = fmt.Sprintf("The sign-in proxy of %s stopped: %s.", profile,
				strings.TrimSuffix(httpx.Unaddressed(err).Error(), "."))
		}
		p.mu.Unlock()
		if owned {
			opened.close()
		}
	}()
	return ""
}

// ensureKey returns the profile's non-loopback proxy access key, generating and saving 32 random bytes as hex if missing.
func (p *Proxy) ensureKey(cfg *config.Config) (string, error) {
	if key := strings.TrimSpace(cfg.Getenv(proxyconfig.KeyVariable)); key != "" {
		return key, nil
	}
	p.keyMu.Lock()
	defer p.keyMu.Unlock()
	if key := strings.TrimSpace(cfg.Getenv(proxyconfig.KeyVariable)); key != "" {
		return key, nil
	}
	key := strs.Random(32)
	if err := cfg.SaveEnv(proxyconfig.KeyVariable, key); err != nil {
		return "", err
	}
	return key, nil
}

// router returns how the profile's listener resolves the upstream route: the provider's account pool picks a ready sign-in, renewing it
// when due, and its keeper offers a renewed or other account when the upstream refuses one.
func (p *Proxy) router(cfg *config.Config, upstream Upstream) func(ctx context.Context) (provider.Route, error) {
	return func(ctx context.Context) (provider.Route, error) {
		route, ok := p.credentials.KindAuth(ctx, p.providers, cfg, upstream.Provider, upstream.Auth)
		if !ok {
			return provider.Route{}, fmt.Errorf("No %s sign-in is ready. Sign in to %s in /providers.", upstream.Title, p.label(upstream))
		}
		return route, nil
	}
}

// upstreamClient returns the client a listener sends upstream requests with: the profile's network settings, a bounded connection
// and first-byte wait, and redirects handed back to the app rather than followed.
func upstreamClient(cfg *config.Config) *http.Client {
	base := httpx.Transport(cfg.Getenv).Clone()
	base.DialContext = httpx.Dialing(&net.Dialer{Timeout: connectWait, KeepAlive: 30 * time.Second})
	base.ResponseHeaderTimeout = readWait
	return &http.Client{Transport: base, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// accepting runs server on taken until it closes. A panic in the accept loop ends the listener with a *transport.CrashError instead of
// ending icebath; net/http itself recovers a panic inside a single request.
func accepting(server *http.Server, taken net.Listener) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = transport.Crashed("serving sign-in proxy requests", p)
		}
	}()
	return server.Serve(taken)
}

// close shuts the server down, waiting a while for open requests, and releases the listener lock.
func (l *listener) close() {
	stop, cancel := context.WithTimeout(context.Background(), shutdownWait)
	defer cancel()
	if err := l.server.Shutdown(stop); err != nil {
		l.server.Close()
	}
	l.client.CloseIdleConnections()
	if l.release != nil {
		l.release()
	}
}

// closeAll shuts down every listener of this process.
func (p *Proxy) closeAll() {
	p.mu.Lock()
	held := p.listening
	p.listening, p.problems = map[string]*listener{}, map[string]string{}
	p.mu.Unlock()
	for _, l := range held {
		l.close()
	}
}

// Standing describes a profile's proxy: whether it is on, whether some icebath process listens for it, whether its resolved listen
// address stays on this computer, where it listens, any non-loopback access key in force, for which upstream, and why it cannot serve.
type Standing struct {
	On, Listening, Here, Local bool
	Address                    string
	Key                        string
	Upstream                   Upstream
	Problem                    string
}

// Standing returns the current state of the profile's proxy.
func (p *Proxy) Standing(cfg *config.Config) Standing {
	address, written := addresses(cfg)
	shown := cmp.Or(address, written)
	standing := Standing{On: cfg.GetBool(proxyconfig.Enabled), Local: Loopback(shown), Address: shown}
	upstream, problem := p.chosen(cfg)
	standing.Upstream = upstream
	p.mu.Lock()
	held, here := p.listening[cfg.Profile()]
	standing.Here = here
	if here && held.bound != "" {
		standing.Address = held.bound
		standing.Local = Loopback(held.bound)
		standing.Key = held.key
	}
	standing.Problem = cmp.Or(p.problems[cfg.Profile()], problem)
	p.mu.Unlock()
	if !standing.Local && standing.Key == "" {
		standing.Key = strings.TrimSpace(cfg.Getenv(proxyconfig.KeyVariable))
	}
	standing.Listening = standing.Here
	if !standing.Here && standing.On {
		if release, free, err := fsx.TryLock(lockPath(cfg)); err == nil {
			if free {
				release()
			} else {
				standing.Listening = true
			}
		}
	}
	if standing.On && !standing.Listening && standing.Problem == "" && !p.host.Claimed(cfg.Profile()) {
		standing.Problem = "No running icebath process runs the profile " + cfg.Profile() + ", so its sign-in proxy is not listening."
	}
	if !standing.On {
		standing.Problem = ""
	}
	return standing
}

// Offer is an upstream with the state of the profile's sign-in for it.
type Offer struct {
	Upstream
	// Ready reports whether the profile holds a sign-in for the upstream, and Expires when its current token runs out, zero if unknown.
	Ready   bool
	Expires time.Time
	// Display name of the upstream's provider
	Label string
}

// Offers returns every registered upstream with the state of the profile's sign-in for it.
func (p *Proxy) Offers(cfg *config.Config) []Offer {
	var out []Offer
	for _, upstream := range p.Upstreams() {
		offer := Offer{Upstream: upstream, Ready: p.ready(cfg, upstream), Label: p.label(upstream)}
		if offer.Ready {
			offer.Expires = p.expires(cfg, upstream)
		}
		out = append(out, offer)
	}
	return out
}

// expires returns when the token of the sign-in the upstream would use runs out, or zero when unknown.
func (p *Proxy) expires(cfg *config.Config, upstream Upstream) time.Time {
	route, ok := p.credentials.KindViewAuth(p.providers, cfg, upstream.Provider, upstream.Auth)
	if !ok {
		return time.Time{}
	}
	instance, ok := p.providers.First(cfg, upstream.Provider)
	if !ok {
		return time.Time{}
	}
	credential, ok := p.credentials.Credential(p.credentials.Carried(instance, route))
	if !ok {
		return time.Time{}
	}
	return credential.Expires
}
