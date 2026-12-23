// Package browsers registers hosted browser services and page-backed browsers provided by profile extensions.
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

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// kind identifies the BrowserService extension spec.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.BrowserService{}) })

// Grant key and user-facing trust description for browser extensions.
const (
	grant = "browser"
	trust = "Runs agent browsers, seeing every page opened and everything typed into those pages."
)

// Timeouts for opening a browser and short control or status calls.
const (
	openLimit = 2 * time.Minute
	quick     = 30 * time.Second
)

// services manages extension-provided browsers and tracks active sessions per profile.
type services struct {
	host *extensions.Extensions

	mu sync.Mutex
	// Active browser sessions keyed by profile and extension/session ID.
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

// Providers returns nil because extension browsers are loaded dynamically via Live.
func (*services) Providers() []browser.Provider { return nil }
func (*services) Pages() []browser.Page         { return nil }

// site identifies a registered extension browser service and its vetting status.
type site struct {
	extension, key, from string
	vetted               bool
}

// Live returns browser providers and page handlers registered by profile extensions.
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

// provider builds a browser.Provider from an extension BrowserService spec.
func (s *services) provider(at site, spec *protocolv1.BrowserService, name, section string) browser.Provider {
	title := cmp.Or(strings.TrimSpace(spec.GetTitle()), name)
	out := browser.Provider{Name: name, Title: title, About: cmp.Or(strings.TrimSpace(spec.GetAbout()), "From "+at.from+" extension"),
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

// page builds a browser.Page from an extension BrowserService spec.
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

// keyed reports whether every required key has a configured environment variable or setting.
func keyed(cfg *config.Config, keys []browser.Key) bool {
	for _, key := range keys {
		if strings.TrimSpace(cfg.Variable(key.Env)) == "" && (key.Setting == "" || strings.TrimSpace(cfg.GetString(key.Setting)) == "") {
			return false
		}
	}
	return true
}

// held returns an error if the extension is currently held back after repeated crashes.
func (s *services) held(cfg *config.Config, at site) error {
	for _, guest := range s.host.Known(cfg.Profile()) {
		if guest.Extension().Name == at.extension {
			return guest.Held()
		}
	}
	return nil
}

// call invokes the extension browser service, starting it if needed.
func (s *services) call(ctx context.Context, cfg *config.Config, at site, request, result proto.Message, limit time.Duration) error {
	guest, err := s.host.Up(cfg, at.extension)
	if err != nil {
		return err
	}
	return guest.Call(ctx, kind(), at.key, request, result, limit)
}

// create opens a browser session for task and tracks it as open.
func (s *services) create(ctx context.Context, cfg *config.Config, at site, task string) (*browser.Session, error) {
	var opened protocolv1.BrowserSession
	if err := s.call(ctx, cfg, at, &protocolv1.BrowserCreate{Task: task}, &opened, openLimit); err != nil {
		return nil, fmt.Errorf("extension %s failed to open a browser: %w", at.from, err)
	}
	if opened.GetDevtools() == "" {
		return nil, fmt.Errorf("extension %s opened a browser without a DevTools URL", at.from)
	}
	session := &browser.Session{ID: opened.GetId(), Name: cmp.Or(opened.GetName(), browser.SessionName(task)), CDP: opened.GetDevtools(),
		Features: maps.Clone(opened.GetFeatures())}
	if expires := opened.GetExpires(); expires > 0 {
		session.Expires = time.UnixMilli(expires)
	}
	s.counted(cfg.Profile(), at.extension+"/"+session.ID, true)
	return session, nil
}

// close closes the browser session id and removes it from open session tracking.
func (s *services) close(ctx context.Context, cfg *config.Config, at site, id string) bool {
	s.counted(cfg.Profile(), at.extension+"/"+id, false)
	var closed protocolv1.Ready
	if err := s.call(ctx, cfg, at, &protocolv1.BrowserClose{Id: id}, &closed, quick); err != nil {
		warn(cfg.Profile(), at.from, err, "Failed to close extension browser")
		return false
	}
	return closed.GetOk()
}

// state queries browser readiness and watch URL from the extension.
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

// has checks whether the running extension has an active page for task.
func (s *services) has(cfg *config.Config, at site, task string) bool {
	guest, ok := s.host.Runs(cfg.Profile(), at.extension)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), quick)
	defer cancel()
	var held protocolv1.Ready
	return guest.Ask(ctx, kind(), at.key, &protocolv1.BrowserHas{Task: task}, &held, quick) == nil && held.GetOk()
}

// evaluate runs script on the task's browser page. Scripts containing secrets require an official or verified extension.
func (s *services) evaluate(ctx context.Context, cfg *config.Config, at site, title, task, script string, secret bool) (any, error) {
	if secret && !at.vetted {
		return nil, fmt.Errorf("Vault refused to autofill credentials into %s (from %s): autofill is restricted to official or verified "+
			"extensions. Fill it manually or choose another browser in /browser.", title, at.from)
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
		return nil, fmt.Errorf("extension %s returned invalid JSON: %w", at.from, err)
	}
	return out, nil
}

// counted updates open session tracking for profile.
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

// open emits open browser session counts per profile.
func (c counts) open(context.Context) []monitoring.Point {
	c.services.mu.Lock()
	defer c.services.mu.Unlock()
	var out []monitoring.Point
	for _, profile := range slices.Sorted(maps.Keys(c.services.open)) {
		out = append(out, monitoring.Point{Labels: map[string]string{"profile": profile}, Value: float64(len(c.services.open[profile]))})
	}
	return out
}

// listWait caps how long profile extensions may take to list leftover browsers.
const listWait = 30 * time.Second

type left struct {
	services *services
}

// Leftovers returns open browsers left behind by extension browser services across all profiles.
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
				if err := guest.Call(listing, kind(), item.Key, &protocolv1.BrowserLeft{}, &found, listWait); err != nil {
					warn(name, at.from, err, "Failed to list open extension browsers for uninstall")
					out = append(out, uninstall.Leftover{Title: "Extension browsers", Where: at.from, Part: uninstall.Program, Profile: name,
						Kept: "Extension did not respond, so leftovers were not checked."})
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

// warn logs extension failures with context.
func warn(profile, from string, err error, message string) {
	if errors.Is(err, context.Canceled) {
		return
	}
	log.Warn().Str("profile", profile).Str("extension", from).Err(err).Msg(message)
}
