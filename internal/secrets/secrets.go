// Secret stores API keys and other variables come from, such as Bitwarden Secrets Manager and 1Password, and the environment each profile
// reads through them: its own .env and what its stores supply over this process's environment
package secrets

import (
	"cmp"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/launch"
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Longest one fetch of a store may take unless its timeout_seconds says otherwise
const FetchTimeout = 120 * time.Second

const (
	// Phase of the startup watchdog's progress lease that a store fetch takes
	storesPhase = "secret_stores"
	// Time between two renewals of the lease of a fetch whose timeout runs past one lease, which the watchdog caps at 15 minutes
	leaseRenew = 10 * time.Minute
)

// Kind of failure of a fetch, which picks the fix a user is told
type Failure string

const (
	NotConfigured Failure = "not_configured"
	BinaryMissing Failure = "binary_missing"
	AuthFailed    Failure = "auth_failed"
	AuthExpired   Failure = "auth_expired"
	RefInvalid    Failure = "ref_invalid"
	Network       Failure = "network"
	EmptyValue    Failure = "empty_value"
	Timeout       Failure = "timeout"
	Internal      Failure = "internal"
)

// How a store hands its secrets over
const (
	// Variables bound one by one to references in the store, such as op:// ones
	Mapped = "mapped"
	// Every secret of a project, each under its own name
	Bulk = "bulk"
)

// Fix of each kind of failure when a store names none of its own, {name} standing for the store
var remedies = map[Failure]string{
	NotConfigured: "Finish setting it up in /secrets.",
	BinaryMissing: "Set it up again in /secrets, which installs the program it needs.",
	AuthFailed:    "Set it up again in /secrets to sign in.",
	AuthExpired:   "The sign-in has expired. Set it up again in /secrets to sign in.",
	Network:       "Check your network connection, then fetch again in /secrets.",
	Timeout:       "If the store is only slow, raise its Timeout in /secrets.",
}

// What a store is, fixed for it
type Spec struct {
	// Name of its section, secrets.<name>, and of its subcommand
	Name string
	// Name in status lines, and the short one variables are said to come from
	Label, Short string
	Shape        string
	// Scheme of the references it resolves, such as op for op://, owned by one store only, a reference of it a user reads as an example,
	// and a sentence saying where a user finds one
	Scheme, Example, Find string
	// Setting of its section naming the variable that holds its own credential, and that variable unless the setting names another; no
	// store may overwrite it
	TokenSetting, TokenEnv string
	// Fix of a kind of failure, {name} standing for the store and {token_env} for the variable of its credential
	Hints map[Failure]string
}

// One fetch of a store's secrets for a profile
type Fetch struct {
	// Settings of the profile, read without the stores, so a fetch never waits on itself
	Config *config.Config
	// Variables the profile has without any store: its .env over this process's environment
	Env map[string]string
	// Nothing kept from an earlier ask stands in for asking: a fetch neither reads nor writes the caches of what the store holds, and a store
	// asked what it lacks asks again what it keeps of how it stands, keeping the new answer
	Fresh bool
}

// What one fetch got
type Result struct {
	// Values by variable
	Secrets  map[string]string
	Warnings []string
	// Why it failed, empty when it did not
	Error string
	Kind  Failure
	// Helper program it ran
	Binary string
}

func (r Result) OK() bool { return r.Error == "" }

// Result failing with the error of the kind
func Failed(text string, kind Failure) Result {
	return Result{Secrets: map[string]string{}, Error: text, Kind: kind}
}

// Store of secrets a plugin brings
type Source interface {
	Spec() Spec
	// Resolves the store's secrets for the profile. A failure is a Result, never a panic
	Fetch(ctx context.Context, fetch Fetch) Result
}

// Store that fetches with settings of its own beyond its credential, such as the project a bulk store pulls: the key of the first of them
// the profile leaves empty, empty once it is configured
type Configurable interface {
	Unconfigured(cfg *config.Config) string
}

type Registrant interface {
	Sources() []Source
}

// Registrant whose stores come and go as it runs, such as those the extensions of a profile offer: its Sources has none, and the stores it
// offers a profile are listed again on every read, one whose name, shape or scheme can't be used left out rather than refused as a mistake
// of the code. Listing reads no setting or variable and starts nothing, since the stores are listed while a variable is being looked up
type Live interface {
	Registrant
	Live(profile string) []Source
}

// Sources fixed once they are registered
type Sources []Source

func (s Sources) Sources() []Source { return s }

type Registry struct {
	registrants []Registrant
	// Host the registry is nested in, nil for the host's own
	host *Secrets
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Stores fixed once they are registered, those of the registries nested in this one among them
func (r *Registry) Sources() []Source {
	var sources []Source
	for _, registrant := range r.registrants {
		sources = append(sources, registrant.Sources()...)
	}
	return sources
}

// Stores the live registrants offer the profile now, those of the registries nested in this one among them
func (r *Registry) Live(profile string) []Source {
	var sources []Source
	for _, registrant := range r.registrants {
		if live, ok := registrant.(Live); ok {
			sources = append(sources, live.Live(profile)...)
		}
	}
	return sources
}

// Host the registry is nested in, through which plugins fetch from other stores and read a profile's environment
func (r *Registry) Host() *Secrets {
	return r.host
}

// The secret stores and the environment of every profile
type Secrets struct {
	Registry
	config *config.Config

	once    sync.Once
	sources []Source

	// Held through each Export, before the lock of any scope
	exporting sync.Mutex

	mu sync.Mutex
	// The stores are asked, from Serve on, and where the user on a profile is told what they did
	serving bool
	teller  Teller
	// Context the fetches a read starts run under, which carries the startup watchdog, nil before Within
	base context.Context
	// What the stores supplied each profile, by profile
	scopes map[string]*scope
	// Profiles told what the first fetch of their stores did
	told map[string]bool
	// Credentials whose stray characters were already said, by profile and name
	warned map[string]bool
	// Stores of live registrants left out that were already said, by profile and name
	left map[string]bool
}

func New(cfg *config.Config) *Secrets {
	secretsconfig.Register(cfg)
	h := &Secrets{config: cfg, scopes: map[string]*scope{}, told: map[string]bool{}, warned: map[string]bool{}, left: map[string]bool{}}
	h.Registry.host = h
	cfg.UseEnvironment(h)
	h.guard(cfg)
	return h
}

// Adds a registrant. A registry nested in the host reaches it through Host
func (h *Secrets) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = h
	}
	h.Registry.Register(registrant)
}

var sourceName = regexp.MustCompile(`^[a-z0-9_]*[a-z0-9][a-z0-9_]*$`)

// Every store of the profile: those fixed at registration in the order they are registered, checked once every plugin registered so a store
// with a bad name or shape, a name or scheme taken twice, is a mistake of the code, then those the live registrants offer it now
func (h *Secrets) all(cfg *config.Config) []Source {
	h.once.Do(func() {
		names, schemes := map[string]bool{}, map[string]string{}
		for _, source := range h.Registry.Sources() {
			spec := source.Spec()
			switch {
			case !sourceName.MatchString(spec.Name):
				panic(fmt.Sprintf("secrets: store name %q is not lower case letters, digits and underscores", spec.Name))
			case spec.Shape != Mapped && spec.Shape != Bulk:
				panic(fmt.Sprintf("secrets: store %s has shape %q, not mapped or bulk", spec.Name, spec.Shape))
			case names[spec.Name]:
				panic("secrets: store " + spec.Name + " is registered twice")
			case spec.Scheme != "" && schemes[spec.Scheme] != "":
				panic(fmt.Sprintf("secrets: scheme %s:// of store %s is owned by store %s", spec.Scheme, spec.Name, schemes[spec.Scheme]))
			}
			names[spec.Name] = true
			if spec.Scheme != "" {
				schemes[spec.Scheme] = spec.Name
			}
			h.sources = append(h.sources, source)
		}
	})
	return h.withLive(cfg.Profile(), h.sources)
}

// The stores fixed at registration with those the live registrants offer the profile now, each live one that can't be used left out and
// said once
func (h *Secrets) withLive(profile string, fixed []Source) []Source {
	live := h.Registry.Live(profile)
	if len(live) == 0 {
		return fixed
	}
	out := slices.Clone(fixed)
	names, schemes := map[string]bool{}, map[string]bool{}
	for _, source := range fixed {
		names[source.Spec().Name] = true
		if scheme := source.Spec().Scheme; scheme != "" {
			schemes[scheme] = true
		}
	}
	for _, source := range live {
		spec := source.Spec()
		if !sourceName.MatchString(spec.Name) || spec.Shape != Mapped && spec.Shape != Bulk || names[spec.Name] ||
			spec.Scheme != "" && schemes[spec.Scheme] {
			h.mu.Lock()
			told := h.left[profile+"/"+spec.Name]
			h.left[profile+"/"+spec.Name] = true
			h.mu.Unlock()
			if !told {
				log.Warn().Str("store", spec.Name).Str("profile", profile).
					Msg("An extension's secret store was skipped because its name, shape or scheme is invalid")
			}
			continue
		}
		names[spec.Name] = true
		if spec.Scheme != "" {
			schemes[spec.Scheme] = true
		}
		out = append(out, source)
	}
	return out
}

// Has the stores of a profile fetched again the next time a variable of it is read, for stores that came or went, such as those of an
// extension that started or stopped, and for a fetch the user asked for. What a store that fails in that fetch set the time before stays
func (h *Secrets) Refresh(profile string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.scopes[profile]; s != nil {
		s.stale.Store(true)
	}
}

// Store of the profile with the name
func (h *Secrets) Source(cfg *config.Config, name string) (Source, bool) {
	for _, source := range h.all(cfg) {
		if source.Spec().Name == name {
			return source, true
		}
	}
	return nil, false
}

// Every store: those secrets.sources names first, in its order, then the others in the order they are registered. The stores are listed
// once and found by name in that list, each name being one store's alone
func (h *Secrets) Ordered(cfg *config.Config) []Source {
	all := h.all(cfg)
	named := make(map[string]Source, len(all))
	for _, source := range all {
		if name := source.Spec().Name; named[name] == nil {
			named[name] = source
		}
	}
	var order []Source
	var unknown []string
	placed := map[string]bool{}
	// A name no store has is said as the order writes the item it reads from, every ${NAME} kept
	for _, item := range cfg.Items(secretsconfig.Sources) {
		for _, name := range item.Used {
			name = strings.TrimSpace(name)
			source, ok := named[name]
			switch {
			case !ok:
				if said := strings.TrimSpace(item.Written); !slices.Contains(unknown, said) {
					unknown = append(unknown, said)
				}
			case !placed[name]:
				placed[name] = true
				order = append(order, source)
			}
		}
	}
	if len(unknown) > 0 {
		known := make([]string, len(all))
		for i, source := range all {
			known[i] = source.Spec().Name
		}
		log.Warn().Msgf("secrets.sources names %s: %s (known: %s)", strs.Count(len(unknown), "unknown source"), strings.Join(unknown, ", "),
			cmp.Or(strings.Join(known, ", "), "none"))
	}
	for _, source := range all {
		if name := source.Spec().Name; !placed[name] {
			placed[name] = true
			order = append(order, source)
		}
	}
	return order
}

// Every store in the order a fetch asks them: those that fill named variables first, so a variable bound to a reference wins over one a store
// holds among all its secrets, then the others, each kind in its place in Ordered
func (h *Secrets) Asked(cfg *config.Config) []Source {
	ordered := h.Ordered(cfg)
	var out []Source
	for _, shape := range []string{Mapped, Bulk} {
		for _, source := range ordered {
			if source.Spec().Shape == shape {
				out = append(out, source)
			}
		}
	}
	return out
}

// Whether the store has every setting it fetches with, its credential aside, and the key of the first one missing when it has not
func (h *Secrets) Configured(cfg *config.Config, source Source) (bool, string) {
	if c, ok := source.(Configurable); ok {
		if missing := c.Unconfigured(cfg); missing != "" {
			return false, missing
		}
	}
	return true, ""
}

// Whether the profile turned the store on
func (h *Secrets) Enabled(cfg *config.Config, name string) bool {
	return cfg.GetBool(secretsconfig.Of(name, secretsconfig.Enabled))
}

// Whether the store's values replace those the shell or the .env set already
func (h *Secrets) Overrides(cfg *config.Config, name string) bool {
	return cfg.GetBool(secretsconfig.Of(name, secretsconfig.Override))
}

// Variable holding the store's own credential for the profile
func (h *Secrets) TokenEnv(cfg *config.Config, spec Spec) string {
	if spec.TokenSetting != "" {
		if named := strings.TrimSpace(cfg.GetString(secretsconfig.Of(spec.Name, spec.TokenSetting))); named != "" {
			return named
		}
	}
	return spec.TokenEnv
}

// Variable holding the store's own credential for the profile as a user wrote its name, every ${NAME} kept: what a user is shown of it,
// where TokenEnv is the variable read
func (h *Secrets) WrittenTokenEnv(cfg *config.Config, spec Spec) string {
	if spec.TokenSetting != "" {
		if named := strings.TrimSpace(cast.ToString(cfg.Written(secretsconfig.Of(spec.Name, spec.TokenSetting)))); named != "" {
			return named
		}
	}
	return spec.TokenEnv
}

// Variables holding the stores' own credentials for the profile, each once in the order of the stores, such as the token of a 1Password
// service account: the one credential that unlocks every other secret, which no command the agent runs gets
func (h *Secrets) CredentialEnv(cfg *config.Config) []string {
	var names []string
	for _, source := range h.all(cfg) {
		spec := source.Spec()
		if spec.TokenSetting == "" && spec.TokenEnv == "" {
			continue
		}
		if name := strings.TrimSpace(h.TokenEnv(cfg, spec)); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// Text a user gave a setting of a store as the store reads it, each ${NAME} standing for the variable it names among those the profile
// has without its stores, as a fetch reads its settings. A reference to a variable that is not set stays as it is written
func Expand(cfg *config.Config, text string) string {
	return cast.ToString(cfg.Plain().Expanded(text))
}

// timeout returns the store's Timeout setting. A store without one gets FetchTimeout.
func (h *Secrets) timeout(cfg *config.Config, name string) time.Duration {
	seconds, err := cast.ToFloat64E(cfg.Get(secretsconfig.Of(name, secretsconfig.Timeout)))
	if err != nil || seconds <= 0 {
		return FetchTimeout
	}
	return time.Duration(seconds * float64(time.Second))
}

// Fix of a failure of the store, empty when there is none to tell, the variable of its credential named as its setting is written
func (h *Secrets) Remedy(cfg *config.Config, spec Spec, kind Failure) string {
	if kind == "" {
		return ""
	}
	hint := cmp.Or(spec.Hints[kind], remedies[kind])
	return strings.TrimSpace(strings.NewReplacer("{name}", spec.Name, "{token_env}", h.WrittenTokenEnv(cfg, spec)).Replace(hint))
}

// Fetches the store's secrets for the profile within its timeout, the variables it reads being the profile's without any store
func (h *Secrets) Fetch(ctx context.Context, cfg *config.Config, source Source, fresh bool) Result {
	plain := cfg.Plain()
	return h.fetch(ctx, source, Fetch{Config: plain, Env: h.unscoped(plain, gaps(plain)), Fresh: fresh})
}

func (h *Secrets) fetch(ctx context.Context, source Source, fetch Fetch) Result {
	spec := source.Spec()
	timeout := h.timeout(fetch.Config, spec.Name)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// The startup watchdog waits as long as the fetch may take, the lease renewed while a timeout past one lease runs
	deadline, _ := ctx.Deadline()
	startup := launch.StartupOf(ctx)
	startup.Lease(time.Until(deadline), storesPhase)
	var renew <-chan time.Time
	if time.Until(deadline) > leaseRenew {
		ticker := time.NewTicker(leaseRenew)
		defer ticker.Stop()
		renew = ticker.C
	}
	done := make(chan Result, 1)
	go func() { done <- source.Fetch(ctx, fetch) }()
	for {
		select {
		case result := <-done:
			if result.Secrets == nil {
				result.Secrets = map[string]string{}
			}
			return result
		case <-ctx.Done():
			return Failed(fmt.Sprintf("%s did not answer within %s, so icebath went on without it.", spec.Label, strs.Span(timeout)), Timeout)
		case <-renew:
			startup.Lease(time.Until(deadline), storesPhase)
		}
	}
}

// Judge of what the next fetch would do with each variable the store hands the profile, as a fetch judges it, given the variables the
// profile has without its stores: skip_invalid for a name no variable can have; skip_token for the store's own credential;
// skip_protected for one no store sets (another store's credential, one of the launch alone, and while the settings come from Remote
// Config where they come from and which bearer goes to its plane); skip_set for one set already that the store does not replace or that
// secrets.preserve_existing keeps; override for one it replaces; export for the rest. A reference a store resolves, such as an op:// one
// left in the .env, is no value the store's would replace
func (h *Secrets) Judge(cfg *config.Config, spec Spec, existing map[string]string) func(name string) string {
	tokenEnv, override, preserve := h.TokenEnv(cfg, spec), h.Overrides(cfg, spec.Name), h.preserved(cfg)
	protected := h.protectedEnv(cfg, h.enabled(cfg))
	return func(name string) string {
		_, guarded := protected[name]
		set := existing[name] != "" && !h.Referenced(cfg, existing[name])
		switch {
		case !config.EnvName(name):
			return "skip_invalid"
		case name == tokenEnv:
			return "skip_token"
		case guarded || config.LaunchOnly(name):
			return "skip_protected"
		case set && (!override || preserve[name]):
			return "skip_set"
		case set:
			return "override"
		}
		return "export"
	}
}

// Variables the profile has without its stores, to judge what a store would replace
func (h *Secrets) Existing(cfg *config.Config) map[string]string {
	return h.unscoped(cfg, gaps(cfg))
}
