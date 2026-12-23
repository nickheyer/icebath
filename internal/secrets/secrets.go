// Package secrets loads API keys and environment variables from external secret stores
// such as Bitwarden Secrets Manager and 1Password.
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/launch"
	secretsconfig "github.com/lotekrelay/icebath/v2/internal/secrets/config"
	secretsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// FetchTimeout is the default timeout for fetching from a secret store.
const FetchTimeout = 120 * time.Second

const (
	// storesPhase is the startup watchdog lease phase for secret store fetches.
	storesPhase = "secret_stores"
	// leaseRenew is the renewal interval for store fetches exceeding one 15-minute watchdog lease.
	leaseRenew = 10 * time.Minute
)

// Failure categorizes a secret store fetch error to determine the remediation hint.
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

// Store shapes.
const (
	// Mapped binds individual variables to store references such as op://.
	Mapped = "mapped"
	// Bulk loads all secrets from a project under their own names.
	Bulk = "bulk"
)

// Default remediation hints per failure kind when a store provides none ({name} expands to the store name).
var remedies = sync.OnceValue(func() map[Failure]string {
	return map[Failure]string{
		NotConfigured: "Finish setting it up from your icebath client, and see what it lacks with /secrets status {name}.",
		BinaryMissing: "Set it up again from your icebath client to install the program it needs.",
		AuthFailed:    "Set it up again from your icebath client to sign in.",
		AuthExpired:   "The sign-in expired. Set it up again from your icebath client to sign in.",
		Network:       "Check the network connection, then load the stores again with /secrets reload.",
		Timeout:       "If the store is slow, raise its timeout with /settings secrets.{name}." + secretsconfig.Timeout + ".",
	}
})

// ActionOf returns the typed action and its words for an action Judge returns, or for one a Preview that applies reports for a
// variable it set (exported, overrode).
func ActionOf(judged string) (secretsv1.Action, string) {
	switch judged {
	case "export":
		return secretsv1.Action_ACTION_EXPORT, "Sets it"
	case "override":
		return secretsv1.Action_ACTION_OVERRIDE, "Replaces the existing value"
	case "exported":
		return secretsv1.Action_ACTION_EXPORTED, "Set"
	case "overrode":
		return secretsv1.Action_ACTION_OVERRODE, "Replaced the existing value"
	case "skip_set":
		return secretsv1.Action_ACTION_SKIP_SET, "Keeps the existing value"
	case "skip_token":
		return secretsv1.Action_ACTION_SKIP_TOKEN, "Skipped: it holds a secret store token"
	case "skip_protected":
		return secretsv1.Action_ACTION_SKIP_PROTECTED, "Skipped: icebath manages it"
	case "skip_invalid":
		return secretsv1.Action_ACTION_SKIP_INVALID, "Skipped: not a valid variable name"
	case "unresolved":
		return secretsv1.Action_ACTION_UNRESOLVED, "Not found in the store"
	}
	return secretsv1.Action_ACTION_UNSPECIFIED, "Unchanged"
}

// Fact is one thing a store says about itself, such as the program it runs or the server it reaches.
type Fact struct{ Label, Value string }

// Describer is implemented by stores that say more about themselves than the state every store shares: the program they run, the
// account or server they reach and their own settings. Describe loads no secret.
type Describer interface {
	Describe(ctx context.Context, fetch Fetch) []Fact
}

// AsWritten returns the value of key as written in settings when it is a ${NAME} reference, and shown otherwise, so a fact gives a
// reference the way the person wrote it.
func AsWritten(cfg *config.Config, key, shown string) string {
	if written := strings.TrimSpace(cast.ToString(cfg.Written(key))); config.Referencing(written) {
		return written
	}
	return shown
}

// Spec describes a secret store's metadata and configuration.
type Spec struct {
	// Name is the config section key (secrets.<name>) and the store name /secrets and SecretService take.
	Name string
	// Label is the display name, and Short is the abbreviated source name.
	Label, Short string
	Shape        string
	// Scheme is the unique URI scheme (e.g., op for op://), Example is a sample reference, and Find explains where to locate one.
	Scheme, Example, Find string
	// TokenSetting and TokenEnv identify the setting and env var holding the store's credential, which cannot be overwritten.
	TokenSetting, TokenEnv string
	// Hints overrides default failure remedies, with {name} and {token_env} expanded.
	Hints map[Failure]string
}

// Fetch provides inputs for a single store fetch.
type Fetch struct {
	// Config is the profile's plain config, read without secret stores to prevent recursion.
	Config *config.Config
	// Env contains the profile's environment variables without secret stores.
	Env map[string]string
	// Fresh bypasses cached values and forces re-checking store readiness.
	Fresh bool
}

// Result contains the output of a single store fetch.
type Result struct {
	// Secrets maps variable names to resolved values.
	Secrets  map[string]string
	Warnings []string
	// Error contains the failure message, or "" on success.
	Error string
	Kind  Failure
	// Binary is the helper executable that ran.
	Binary string
}

func (r Result) OK() bool { return r.Error == "" }

// Failed constructs an error Result with the given message and failure kind.
func Failed(text string, kind Failure) Result {
	return Result{Secrets: map[string]string{}, Error: text, Kind: kind}
}

// Source represents a secret store plugin.
type Source interface {
	Spec() Spec
	// Fetch resolves the store's secrets for the profile, returning errors in Result rather than panicking.
	Fetch(ctx context.Context, fetch Fetch) Result
}

// Configurable is implemented by stores requiring settings beyond their credential.
// Unconfigured returns the first missing setting key.
type Configurable interface {
	Unconfigured(cfg *config.Config) string
}

type Registrant interface {
	Sources() []Source
}

// Live is implemented by registrants with stores discovered dynamically at runtime (for example, from extensions).
type Live interface {
	Registrant
	Live(profile string) []Source
}

// Sources is a static slice of registered stores.
type Sources []Source

func (s Sources) Sources() []Source { return s }

type Registry struct {
	registrants []Registrant
	// host is the parent Secrets instance (nil on the root registry).
	host *Secrets
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

// Sources returns statically registered stores, including nested registries.
func (r *Registry) Sources() []Source {
	var sources []Source
	for _, registrant := range r.registrants {
		sources = append(sources, registrant.Sources()...)
	}
	return sources
}

// Live returns dynamically discovered stores for the profile.
func (r *Registry) Live(profile string) []Source {
	var sources []Source
	for _, registrant := range r.registrants {
		if live, ok := registrant.(Live); ok {
			sources = append(sources, live.Live(profile)...)
		}
	}
	return sources
}

// Host returns the parent Secrets instance for plugins.
func (r *Registry) Host() *Secrets {
	return r.host
}

// Secrets manages secret stores and resolved environments across profiles.
type Secrets struct {
	Registry
	config *config.Config

	once    sync.Once
	sources []Source

	// exporting serializes Export calls before any scope lock is acquired.
	exporting sync.Mutex

	mu sync.Mutex
	// serving is set by Serve, and teller delivers user notifications.
	serving bool
	teller  Teller
	// base is the process context (carrying the startup watchdog), nil before Within.
	base context.Context
	// scopes caches fetched secret results per profile.
	scopes map[string]*scope
	// told tracks profiles that have already received an initial fetch error notification.
	told map[string]bool
	// warned tracks credentials already reported for non-ASCII characters.
	warned map[string]bool
	// left tracks invalid live-registrant stores already logged.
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

// Register adds a registrant, attaching nested registries to this host.
func (h *Secrets) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = h
	}
	h.Registry.Register(registrant)
}

var sourceName = lazyRegexp(`^[a-z0-9_]*[a-z0-9][a-z0-9_]*$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// all validates and caches statically registered stores, then appends active live stores for the profile.
func (h *Secrets) all(cfg *config.Config) []Source {
	h.once.Do(func() {
		names, schemes := map[string]bool{}, map[string]string{}
		named := sourceName()
		for _, source := range h.Registry.Sources() {
			spec := source.Spec()
			switch {
			case !named.MatchString(spec.Name):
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

// withLive appends valid live stores for profile, logging and skipping invalid entries once.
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
	named := sourceName()
	for _, source := range live {
		spec := source.Spec()
		if !named.MatchString(spec.Name) || spec.Shape != Mapped && spec.Shape != Bulk || names[spec.Name] ||
			spec.Scheme != "" && schemes[spec.Scheme] {
			h.mu.Lock()
			told := h.left[profile+"/"+spec.Name]
			h.left[profile+"/"+spec.Name] = true
			h.mu.Unlock()
			if !told {
				log.Warn().Str("store", spec.Name).Str("profile", profile).
					Msg("Skipped an extension secret store due to an invalid name, shape, or scheme")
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

// Refresh marks the profile's secret scope stale so the next read re-fetches stores while retaining prior values on failure.
func (h *Secrets) Refresh(profile string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s := h.scopes[profile]; s != nil {
		s.stale.Store(true)
	}
}

// Source returns the store with the given name for the profile.
func (h *Secrets) Source(cfg *config.Config, name string) (Source, bool) {
	for _, source := range h.all(cfg) {
		if source.Spec().Name == name {
			return source, true
		}
	}
	return nil, false
}

// Ordered returns all stores in secrets.sources order, followed by remaining stores in registration order.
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
	// Preserve ${NAME} syntax when logging unknown store names.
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
		log.Warn().Msgf("secrets.sources lists %s: %s (known: %s)", strs.Count(len(unknown), "unknown source"), strings.Join(unknown, ", "),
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

// Asked returns stores in fetch order: mapped stores first so explicit references override bulk stores, preserving Ordered within each shape.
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

// Configured reports whether source has all required non-credential settings, returning the first missing key if not.
func (h *Secrets) Configured(cfg *config.Config, source Source) (bool, string) {
	if c, ok := source.(Configurable); ok {
		if missing := c.Unconfigured(cfg); missing != "" {
			return false, missing
		}
	}
	return true, ""
}

// Enabled reports whether the store is enabled for the profile.
func (h *Secrets) Enabled(cfg *config.Config, name string) bool {
	return cfg.GetBool(secretsconfig.Of(name, secretsconfig.Enabled))
}

// Overrides reports whether the store replaces existing shell or .env variables.
func (h *Secrets) Overrides(cfg *config.Config, name string) bool {
	return cfg.GetBool(secretsconfig.Of(name, secretsconfig.Override))
}

// TokenEnv returns the environment variable name holding the store's credential.
func (h *Secrets) TokenEnv(cfg *config.Config, spec Spec) string {
	if spec.TokenSetting != "" {
		if named := strings.TrimSpace(cfg.GetString(secretsconfig.Of(spec.Name, spec.TokenSetting))); named != "" {
			return named
		}
	}
	return spec.TokenEnv
}

// WrittenTokenEnv returns the unexpanded credential variable setting for display.
func (h *Secrets) WrittenTokenEnv(cfg *config.Config, spec Spec) string {
	if spec.TokenSetting != "" {
		if named := strings.TrimSpace(cast.ToString(cfg.Written(secretsconfig.Of(spec.Name, spec.TokenSetting)))); named != "" {
			return named
		}
	}
	return spec.TokenEnv
}

// CredentialEnv returns deduplicated credential variable names across all stores so commands do not inherit them.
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

// Expand resolves ${NAME} references in text against the profile's unscoped environment, keeping unset references as written.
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

// Remedy returns the user-facing remediation hint for a store failure, keeping {token_env} as written.
func (h *Secrets) Remedy(cfg *config.Config, spec Spec, kind Failure) string {
	if kind == "" {
		return ""
	}
	hint := cmp.Or(spec.Hints[kind], remedies()[kind])
	return strings.TrimSpace(strings.NewReplacer("{name}", spec.Name, "{token_env}", h.WrittenTokenEnv(cfg, spec)).Replace(hint))
}

// Fetch runs a store fetch within its timeout using the profile's unscoped environment.
func (h *Secrets) Fetch(ctx context.Context, cfg *config.Config, source Source, fresh bool) Result {
	plain := cfg.Plain()
	return h.fetch(ctx, source, Fetch{Config: plain, Env: h.unscoped(plain, gaps(plain)), Fresh: fresh})
}

func (h *Secrets) fetch(ctx context.Context, source Source, fetch Fetch) Result {
	spec := source.Spec()
	timeout := h.timeout(fetch.Config, spec.Name)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// Lease the startup watchdog for the fetch timeout, renewing periodically for longer fetches.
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
			return Failed(fmt.Sprintf("%s did not respond within %s, so icebath continued without it.", spec.Label, strs.Span(timeout)), Timeout)
		case <-renew:
			startup.Lease(time.Until(deadline), storesPhase)
		}
	}
}

// Judge returns a classifier for how the next fetch will handle each variable
// (export, override, skip_set, skip_token, skip_protected, or skip_invalid).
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

// Existing returns the profile's unscoped environment variables for evaluating store overrides.
func (h *Secrets) Existing(cfg *config.Config) map[string]string {
	return h.unscoped(cfg, gaps(cfg))
}
