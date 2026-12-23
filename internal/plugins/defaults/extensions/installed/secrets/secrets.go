// Package secrets exposes secret stores registered by running profile extensions.
// Listing stores avoids reading settings or triggering fetches, since starting an extension reads the profile environment.
package secrets

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	secretsconfig "github.com/lotekrelay/icebath/v2/internal/secrets/config"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
)

// kind is the extension protocol identifier for secret stores.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.SecretStore{}) })

// asked is the setting name listing specific variables to fetch. When unset, all variables are requested.
const asked = "variables"

type stores struct {
	host *extensions.Extensions
}

func Register(registry *secrets.Registry, cfg *config.Config, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "secret store", Spec: &protocolv1.SecretStore{}, Private: true}}})
	s := stores{host: kinds.Host()}
	registry.Register(s)
	cfg.Register(sections{stores: s, host: registry.Host()})
	s.follow(registry.Host())
}

// Sources returns nil because extension secret stores are registered dynamically.
func (stores) Sources() []secrets.Source { return nil }

// Live returns secret stores offered by running extensions for the profile.
func (s stores) Live(profile string) []secrets.Source {
	var out []secrets.Source
	for _, o := range s.offered(profile) {
		out = append(out, o)
	}
	return out
}

// offered returns all secret store registrations from running extensions for the profile.
func (s stores) offered(profile string) []store {
	var out []store
	for _, guest := range s.host.Running(profile) {
		for _, item := range extensions.Specs[protocolv1.SecretStore](guest) {
			out = append(out, store{guest: guest, key: item.Key, spec: item.Spec})
		}
	}
	return out
}

// follow refreshes a profile's secret stores when running extension registrations change.
func (s stores) follow(host *secrets.Secrets) {
	var mu sync.Mutex
	offered := map[string]string{}
	s.host.Listen(func(profile string) {
		var names []string
		for _, o := range s.offered(profile) {
			names = append(names, o.guest.Extension().Name+"/"+o.name())
		}
		slices.Sort(names)
		now := strings.Join(names, ",")
		mu.Lock()
		changed := offered[profile] != now
		offered[profile] = now
		mu.Unlock()
		if changed {
			s.host.Go(func() { host.Refresh(profile) })
		}
	})
}

// store represents a single secret store offered by an extension.
type store struct {
	guest *extensions.Guest
	key   string
	spec  *protocolv1.SecretStore
}

// name returns the normalized setting key name for the store.
func (s store) name() string {
	return strings.ToLower(strings.TrimSpace(cmp.Or(s.spec.GetName(), s.key)))
}

func (s store) title() string {
	return cmp.Or(s.spec.GetTitle(), s.name())
}

func (s store) Spec() secrets.Spec {
	return secrets.Spec{Name: s.name(), Label: s.title(), Short: s.title(), Shape: secrets.Bulk, Hints: map[secrets.Failure]string{
		secrets.NotConfigured: "Enable extension " + s.guest.Extension().Title() + " with /extensions on " + s.guest.Extension().Name +
			", or restart it with /extensions restart " + s.guest.Extension().Name + "."}}
}

// Fetch queries the running extension for secrets without restarting it if stopped.
func (s store) Fetch(ctx context.Context, fetch secrets.Fetch) secrets.Result {
	if fetch.Config == nil || fetch.Config.Profile() != s.guest.Profile() || !s.guest.Running() {
		return secrets.Failed("Extension "+s.guest.Extension().Title()+" is not running for this profile.", secrets.NotConfigured)
	}
	defer s.guest.Fetching()()
	names := fetch.Config.GetStringSlice(secretsconfig.Of(s.name(), asked))
	var answer protocolv1.Secrets
	if err := s.guest.Ask(ctx, kind(), s.key, &protocolv1.SecretFetch{Names: names}, &answer, 0); err != nil {
		return secrets.Failed(err.Error(), secrets.Internal)
	}
	values := answer.GetValues()
	if values == nil {
		values = map[string]string{}
	}
	// Filter out any extra variables not explicitly requested.
	if len(names) > 0 {
		maps.DeleteFunc(values, func(name, _ string) bool { return !slices.Contains(names, name) })
	}
	return secrets.Result{Secrets: values}
}

// sections provides configuration sections for active secret stores in a profile.
type sections struct {
	stores stores
	host   *secrets.Secrets
}

func (sections) Prefixes() []string {
	return []string{secretsconfig.Key}
}

func (s sections) Sections(values *config.Config) []config.Section {
	var out []config.Section
	for _, offered := range s.stores.offered(values.Profile()) {
		found, ok := s.host.Source(values, offered.name())
		if held, own := found.(store); !ok || !own || held.guest != offered.guest || held.key != offered.key {
			continue
		}
		name, title := offered.name(), offered.title()
		out = append(out, config.Section{Key: secretsconfig.Section(name), Parent: secretsconfig.Key, Title: title,
			About: cmp.Or(offered.spec.GetAbout(), "Load API keys from extension "+offered.guest.Extension().Title()), Order: 40,
			Settings: []config.Setting{
				{Key: secretsconfig.Of(name, secretsconfig.Enabled), Title: "Load", About: "Load API keys and other variables from " + title + ".",
					Default: false, Custom: true, Domain: &config.Domain{
						Domain:   "secrets",
						Service:  secretsv1connect.SecretServiceName,
						RPCs:     []string{"Sources", "Switch", "Reload", "Preview"},
						Resource: name,
						Label:    "Secrets",
					}},
				{Key: secretsconfig.Of(name, secretsconfig.Override), Title: "Replace", About: "Replace values that your shell or keys file already set.",
					Default: false},
				{Key: secretsconfig.Of(name, secretsconfig.Timeout), Title: "Timeout", About: "Wait limit for loading secrets before continuing.",
					Default: 2 * time.Minute, Min: config.Bound(time.Second), Advanced: true},
				{Key: secretsconfig.Of(name, asked), Title: "Variables", About: "Variables to load from " + title + ".", Default: []string{},
					Empty: true, Entry: &config.Entry{Noun: "variable"}, Advanced: true},
			}})
	}
	return out
}
