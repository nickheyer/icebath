// Secret stores the code of the extensions of a profile offers, each asked of its extension as it runs for that profile, with the settings
// every store has. The stores are listed while a variable is being looked up, so listing reads no setting or variable and starts nothing:
// starting an extension reads the profile's environment, which asks the stores
package secrets

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Kind of the secret stores of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.SecretStore{})

// Setting of a store's section naming the variables asked of it, every one it holds when it names none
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

// No store is fixed, every one comes and goes with its extension
func (stores) Sources() []secrets.Source { return nil }

// Stores of the profile, from what its running extensions registered
func (s stores) Live(profile string) []secrets.Source {
	var out []secrets.Source
	for _, o := range s.offered(profile) {
		out = append(out, o)
	}
	return out
}

// Stores the extensions running for the profile offer now, in the order of their extensions' names
func (s stores) offered(profile string) []store {
	var out []store
	for _, guest := range s.host.Running(profile) {
		for _, item := range extensions.Specs[protocolv1.SecretStore](guest) {
			out = append(out, store{guest: guest, key: item.Key, spec: item.Spec})
		}
	}
	return out
}

// Has the profile's stores fetched again whenever the stores its running extensions offer change, such as once an extension with one started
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

// One store an extension offers
type store struct {
	guest *extensions.Guest
	key   string
	spec  *protocolv1.SecretStore
}

// Name of the store, as its section and the order of the stores name it
func (s store) name() string {
	return strings.ToLower(strings.TrimSpace(cmp.Or(s.spec.GetName(), s.key)))
}

func (s store) title() string {
	return cmp.Or(s.spec.GetTitle(), s.name())
}

func (s store) Spec() secrets.Spec {
	return secrets.Spec{Name: s.name(), Label: s.title(), Short: s.title(), Shape: secrets.Bulk, Hints: map[secrets.Failure]string{
		secrets.NotConfigured: "Turn on the extension " + s.guest.Extension().Title() + " in /extensions, or start it again there."}}
}

// Asks the extension while it runs for the profile of the fetch, never starting it. The extension reads the profile's settings and
// variables without the stores meanwhile
func (s store) Fetch(ctx context.Context, fetch secrets.Fetch) secrets.Result {
	if fetch.Config == nil || fetch.Config.Profile() != s.guest.Profile() || !s.guest.Running() {
		return secrets.Failed("The extension "+s.guest.Extension().Title()+" is not running for this profile.", secrets.NotConfigured)
	}
	defer s.guest.Fetching()()
	names := fetch.Config.GetStringSlice(secretsconfig.Of(s.name(), asked))
	var answer protocolv1.Secrets
	if err := s.guest.Ask(ctx, kind, s.key, &protocolv1.SecretFetch{Names: names}, &answer, 0); err != nil {
		return secrets.Failed(err.Error(), secrets.Internal)
	}
	values := answer.GetValues()
	if values == nil {
		values = map[string]string{}
	}
	// What was asked for alone, whatever more the store answered
	if len(names) > 0 {
		maps.DeleteFunc(values, func(name, _ string) bool { return !slices.Contains(names, name) })
	}
	return secrets.Result{Secrets: values}
}

// Sections of the stores the running extensions of a profile offer, each with the settings every store has. A store the host leaves out of
// the profile's stores has none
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
			About: cmp.Or(offered.spec.GetAbout(), "Load API keys from the extension "+offered.guest.Extension().Title()), Order: 40,
			Settings: []config.Setting{
				{Key: secretsconfig.Of(name, secretsconfig.Enabled), Title: "Load", About: "Load API keys and other variables from " + title + ".",
					Default: false, Custom: true},
				{Key: secretsconfig.Of(name, secretsconfig.Override), Title: "Replace", About: "Replace values that your shell or keys file already set.",
					Default: false},
				{Key: secretsconfig.Of(name, secretsconfig.Timeout), Title: "Timeout", About: "How long loading may take before icebath goes on without it.",
					Default: 2 * time.Minute, Min: config.Bound(time.Second), DefaultBelow: true, Advanced: true},
				{Key: secretsconfig.Of(name, asked), Title: "Variables", About: "The variables loaded from " + title + ".", Default: []string{},
					Empty: true, Entry: &config.Entry{Noun: "variable"}, Advanced: true},
			}})
	}
	return out
}
