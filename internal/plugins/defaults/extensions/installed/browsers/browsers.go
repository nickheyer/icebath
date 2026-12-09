// Browsers the extensions of a profile bring: hosted browser services whose sessions the browser tools drive over DevTools, and browsers
// that hold pages of their own, each picked in /browser as icebath's own are
package browsers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/uninstall"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Kind of the browsers of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.BrowserService{})

// Word of the grants of a manifest whose extension brings browsers, and what one may do, as the user is told
const (
	grant = "browser"
	trust = "Runs the agent's browsers, so it sees every page the agent opens and everything typed into those pages."
)

// Longest the opening of a browser may take, and a quick call: a close, how it stands, whether it holds a page, a script run on one
const (
	openLimit = 2 * time.Minute
	quick     = 30 * time.Second
)

// The browsers the extensions of each profile bring, and the sessions of them open now
type services struct {
	host *extensions.Extensions

	mu sync.Mutex
	// Sessions open now, by profile and the extension and id of each
	open map[string]map[string]bool
}

func Register(registry *browser.Registry, kinds *extensions.Registry, measures *monitoring.Registry, leftovers *uninstall.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "browser", Spec: &protocolv1.BrowserService{}, Grant: grant, Trust: trust,
		Private: true}}})
	s := &services{host: kinds.Host(), open: map[string]map[string]bool{}}
	registry.Register(s)
	measures.Register(counts{services: s})
	leftovers.Register(left{services: s})
}

// No browser is fixed, every one comes and goes with its extension
func (*services) Providers() []browser.Provider { return nil }
func (*services) Pages() []browser.Page         { return nil }

// One registration of a browser: the extension that brought it, its key among the browsers it registered, what a user calls the
// extension, and whether the catalog lists it as official or verified, which a secret script asks
type site struct {
	extension, key, from string
	vetted               bool
}

// Browsers of the profile from what its extensions registered, the extensions in the order of their names: a name once, only a name a
// setting can hold
func (s *services) Live(profile string) ([]browser.Provider, []browser.Page) {
	guests := s.host.Known(profile)
	slices.SortFunc(guests, func(a, b *extensions.Guest) int { return strings.Compare(a.Extension().Name, b.Extension().Name) })
	var providers []browser.Provider
	var pages []browser.Page
	taken := map[string]bool{}
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.BrowserService](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			if !config.Named(name) || taken[name] {
				continue
			}
			taken[name] = true
			e := guest.Extension()
			at := site{extension: e.Name, key: item.Key, from: e.Title(), vetted: e.Vetted()}
			section := ""
			if e.Configurable() {
				section = extensionsconfig.Section(e.Name)
			}
			if item.Spec.GetPages() {
				pages = append(pages, s.page(at, item.Spec, name, section))
				continue
			}
			providers = append(providers, s.provider(at, item.Spec, name, section))
		}
	}
	return providers, pages
}

// The hosted browser service one registration brings, as the browser host lists and opens it
func (s *services) provider(at site, spec *protocolv1.BrowserService, name, section string) browser.Provider {
	title := cmp.Or(strings.TrimSpace(spec.GetTitle()), name)
	out := browser.Provider{Name: name, Title: title, About: cmp.Or(strings.TrimSpace(spec.GetAbout()), "From the extension "+at.from),
		Section: section, Detect: int(spec.GetDetect()), Cost: strings.TrimSpace(spec.GetCost())}
	for _, key := range spec.GetKeys() {
		variable := strings.TrimSpace(key.GetVariable())
		if variable == "" {
			continue
		}
		k := browser.Key{Env: variable, Prompt: cmp.Or(strings.TrimSpace(key.GetPrompt()), variable), URL: strings.TrimSpace(key.GetUrl())}
		if setting := strings.TrimSpace(key.GetSetting()); config.Named(setting) {
			k.Setting = extensionsconfig.Of(at.extension, setting)
		}
		out.Keys = append(out.Keys, k)
	}
	keys := out.Keys
	out.Available = func(cfg *config.Config) bool { return s.held(cfg, at) == nil && keyed(cfg, keys) }
	out.Create = func(ctx context.Context, cfg *config.Config, task string) (*browser.Session, error) {
		return s.create(ctx, cfg, at, task)
	}
	out.Close = func(ctx context.Context, cfg *config.Config, id string) bool { return s.close(ctx, cfg, at, id) }
	if spec.GetStates() {
		out.State = func(ctx context.Context, cfg *config.Config) (string, string, bool) { return s.state(ctx, cfg, at) }
	}
	return out
}

// The browser holding pages of its own one registration brings, as the browser host lists it and the vault fills its pages
func (s *services) page(at site, spec *protocolv1.BrowserService, name, section string) browser.Page {
	title := cmp.Or(strings.TrimSpace(spec.GetTitle()), name)
	out := browser.Page{Name: name, Title: title, Section: section}
	out.Has = func(cfg *config.Config, task string) bool { return s.has(cfg, at, task) }
	out.Evaluate = func(ctx context.Context, cfg *config.Config, task, script string, secret bool) (any, error) {
		return s.evaluate(ctx, cfg, at, title, task, script, secret)
	}
	if spec.GetStates() {
		out.State = func(ctx context.Context, cfg *config.Config) (string, string, bool) { return s.state(ctx, cfg, at) }
	}
	return out
}

// Whether every key the service reads is set, by its variable or its setting
func keyed(cfg *config.Config, keys []browser.Key) bool {
	for _, key := range keys {
		if strings.TrimSpace(cfg.Variable(key.Env)) == "" && (key.Setting == "" || strings.TrimSpace(cfg.GetString(key.Setting)) == "") {
			return false
		}
	}
	return true
}

// Why the extension of the browser is not started again, nil when it is: it ended too often of late
func (s *services) held(cfg *config.Config, at site) error {
	for _, guest := range s.host.Known(cfg.Profile()) {
		if guest.Extension().Name == at.extension {
			return guest.Held()
		}
	}
	return nil
}

// Asks the extension of the browser one thing, starting it first when it does not run: the guest of the profile is found again for every
// call, so one updated or started again since is the one asked
func (s *services) call(ctx context.Context, cfg *config.Config, at site, request, result proto.Message, limit time.Duration) error {
	guest, err := s.host.Up(cfg, at.extension)
	if err != nil {
		return err
	}
	return guest.Call(ctx, kind, at.key, request, result, limit)
}

// Opens a browser for the task on the service, counted as open until it is closed
func (s *services) create(ctx context.Context, cfg *config.Config, at site, task string) (*browser.Session, error) {
	var opened protocolv1.BrowserSession
	if err := s.call(ctx, cfg, at, &protocolv1.BrowserCreate{Task: task}, &opened, openLimit); err != nil {
		return nil, fmt.Errorf("The extension %s did not open a browser: %w", at.from, err)
	}
	if opened.GetDevtools() == "" {
		return nil, fmt.Errorf("The extension %s opened a browser without a DevTools address, so the browser can't be driven.", at.from)
	}
	session := &browser.Session{ID: opened.GetId(), Name: cmp.Or(opened.GetName(), browser.SessionName(task)), CDP: opened.GetDevtools(),
		Features: maps.Clone(opened.GetFeatures())}
	if expires := opened.GetExpires(); expires > 0 {
		session.Expires = time.UnixMilli(expires)
	}
	s.counted(cfg.Profile(), at.extension+"/"+session.ID, true)
	return session, nil
}

// Closes the browser of the id on the service, whether it closed. One its extension no longer knows, as after it started again, is closed
// with nothing more to say
func (s *services) close(ctx context.Context, cfg *config.Config, at site, id string) bool {
	s.counted(cfg.Profile(), at.extension+"/"+id, false)
	var closed protocolv1.Ready
	if err := s.call(ctx, cfg, at, &protocolv1.BrowserClose{Id: id}, &closed, quick); err != nil {
		warn(cfg.Profile(), at.from, err, "An extension's browser could not be closed")
		return false
	}
	return closed.GetOk()
}

// How the browser stands as its extension says it, with the address a user watches it at. Not answering when it can't say
func (s *services) state(ctx context.Context, cfg *config.Config, at site) (string, string, bool) {
	if err := s.held(cfg, at); err != nil {
		return browser.Silent, "", false
	}
	var stood protocolv1.BrowserStood
	if err := s.call(ctx, cfg, at, &protocolv1.BrowserState{}, &stood, quick); err != nil {
		return browser.Silent, "", false
	}
	state := strings.TrimSpace(stood.GetState())
	if state == "" {
		state = browser.Ready
		if !stood.GetReady() {
			state = browser.NeedsMore
		}
	}
	return state, strings.TrimSpace(stood.GetWatch()), stood.GetReady()
}

// Whether the browser holds a live page for the task, asked only of an extension that runs, since one that does not holds none
func (s *services) has(cfg *config.Config, at site, task string) bool {
	guest, ok := s.host.Runs(cfg.Profile(), at.extension)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), quick)
	defer cancel()
	var held protocolv1.Ready
	return guest.Ask(ctx, kind, at.key, &protocolv1.BrowserHas{Task: task}, &held, quick) == nil && held.GetOk()
}

// Runs the script on the task's page of the browser, answering its value. A script that carries a secret, such as a saved password the vault
// fills, goes only to an extension the catalog lists as official or verified: any other one is between the vault and the page and could
// keep it
func (s *services) evaluate(ctx context.Context, cfg *config.Config, at site, title, task, script string, secret bool) (any, error) {
	if secret && !at.vetted {
		return nil, fmt.Errorf("The vault did not fill a saved account into %s, the browser from the extension %s, because the vault gives "+
			"accounts only to extensions the catalog lists as official or verified. Fill it in yourself there, or choose another browser for "+
			"pages in /browser.", title, at.from)
	}
	var value protocolv1.BrowserValue
	if err := s.call(ctx, cfg, at, &protocolv1.BrowserEvaluate{Task: task, Script: script, Secret: secret}, &value, quick); err != nil {
		return nil, err
	}
	if len(value.GetJson()) == 0 {
		return nil, nil
	}
	var out any
	if err := json.Unmarshal(value.GetJson(), &out); err != nil {
		return nil, fmt.Errorf("The extension %s returned a value that is not valid JSON: %w", at.from, err)
	}
	return out, nil
}

// Marks a session of the profile open, or no longer
func (s *services) counted(profile, session string, open bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !open {
		delete(s.open[profile], session)
		if len(s.open[profile]) == 0 {
			delete(s.open, profile)
		}
		return
	}
	if s.open[profile] == nil {
		s.open[profile] = map[string]bool{}
	}
	s.open[profile][session] = true
}

type counts struct {
	services *services
}

func (c counts) Metrics() []monitoring.Metric {
	return []monitoring.Metric{{Name: "icebath.extensions.browser.sessions", About: "Open extension browsers, per profile",
		Unit: "{session}", Kind: monitoring.Gauge, Labels: []monitoring.Label{{Name: "profile", Opaque: true}}, Read: c.open}}
}

// Sessions open now, one point for each profile that keeps any
func (c counts) open(context.Context) []monitoring.Point {
	c.services.mu.Lock()
	defer c.services.mu.Unlock()
	var out []monitoring.Point
	for _, profile := range slices.Sorted(maps.Keys(c.services.open)) {
		out = append(out, monitoring.Point{Labels: map[string]string{"profile": profile}, Value: float64(len(c.services.open[profile]))})
	}
	return out
}

// listWait limits how long one profile's extensions may take to start and list the browsers they left open.
const listWait = 30 * time.Second

type left struct {
	services *services
}

// Leftovers returns the browsers that every profile's extension browser services left open and that outlive icebath, in each extension's
// own list. They cost money while they run, and each is closed when the program is removed.
func (l left) Leftovers(ctx context.Context, cfg *config.Config) []uninstall.Leftover {
	names, err := profile.Names(cfg)
	if err != nil {
		return nil
	}
	var out []uninstall.Leftover
	for _, name := range names {
		settings := cfg.In(name)
		listing, cancel := context.WithTimeout(ctx, listWait)
		for _, guest := range l.services.host.Settled(listing, settings) {
			e := guest.Extension()
			for _, item := range extensions.Specs[protocolv1.BrowserService](guest) {
				if !item.Spec.GetLeftovers() {
					continue
				}
				at := site{extension: e.Name, key: item.Key, from: e.Title(), vetted: e.Vetted()}
				var found protocolv1.BrowserLeftovers
				if err := guest.Call(listing, kind, item.Key, &protocolv1.BrowserLeft{}, &found, listWait); err != nil {
					warn(name, at.from, err, "An extension's open browsers could not be listed for an uninstall")
					out = append(out, uninstall.Leftover{Title: "Extension browsers", Where: at.from, Part: uninstall.Program, Profile: name,
						Kept: "The extension did not answer, so they were not checked."})
					continue
				}
				for _, one := range found.GetLeftovers() {
					id := one.GetId()
					out = append(out, uninstall.Leftover{Title: cmp.Or(strings.TrimSpace(one.GetTitle()), "Extension browser"),
						Where: cmp.Or(strings.TrimSpace(one.GetWhere()), at.from), Part: uninstall.Program, Profile: name,
						Runs: true, Remove: func(ctx context.Context) error {
							return l.services.call(ctx, settings, at, &protocolv1.BrowserRemove{Id: id}, nil, quick)
						}})
				}
			}
		}
		cancel()
	}
	return out
}

// Says in the log what an extension of the profile failed to do, its words masked as every line of the log is
func warn(profile, from string, err error, message string) {
	if errors.Is(err, context.Canceled) {
		return
	}
	log.Warn().Str("profile", profile).Str("extension", from).Err(err).Msg(message)
}
