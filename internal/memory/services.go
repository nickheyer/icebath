package memory

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Offer is a memory service this profile cannot use yet: a catalog extension it has not installed, or one it installed and turned off.
type Offer struct {
	Name, Title string
	// Off is true for a service that is installed but turned off.
	Off bool
	// Install is the slash command that installs it, or turns it on when Off.
	Install string
}

// Offering is implemented by registrants that know installable memory services not available to a profile yet.
type Offering interface {
	Offers(ctx context.Context, cfg *config.Config) []Offer
}

// Offers returns the installable memory services every Offering registrant knows for cfg's profile.
func (m *Memory) Offers(ctx context.Context, cfg *config.Config) []Offer {
	var out []Offer
	for _, registrant := range m.registrants {
		if offering, ok := registrant.(Offering); ok {
			out = append(out, offering.Offers(ctx, cfg)...)
		}
	}
	return out
}

// Programs hands over the package host that installs a memory service's program when the service is chosen.
func (m *Memory) Programs(host *packages.Packages) {
	m.packages = host
}

// Tooling hands over the tool registry that reports whether the memory tool is offered to the agent.
func (m *Memory) Tooling(registry *tools.Registry) {
	m.tools = registry
}

// ToolOffered reports whether any memory tool is offered to the agent in cfg's profile.
func (m *Memory) ToolOffered(cfg *config.Config) bool {
	if m.tools == nil || Hosted(cfg) {
		return false
	}
	return slices.ContainsFunc(m.tools.Offered(&tools.Env{Config: cfg}), func(def tools.Def) bool { return def.Toolset == Toolset })
}

// Hint names how much setup kind needs, from whether its settings are secrets.
func Hint(cfg *config.Config, kind Kind) string {
	secret, plain := false, false
	for _, key := range kind.Settings {
		if _, setting, ok := cfg.Setting(key); ok && setting.Secret {
			secret = true
		} else if ok {
			plain = true
		}
	}
	switch {
	case secret && plain:
		return "API key or local"
	case secret:
		return "requires an API key"
	case plain:
		return "local"
	}
	return "no setup needed"
}

// Missing returns the titles of kind's settings that have no value, when kind reports it is not ready.
func Missing(cfg *config.Config, kind Kind) []string {
	if kind.Lacks == nil || kind.Lacks(cfg) == "" {
		return nil
	}
	var out []string
	for _, key := range kind.Settings {
		if _, setting, ok := cfg.Setting(key); ok && strings.TrimSpace(cfg.GetString(key)) == "" {
			out = append(out, cmp.Or(setting.Title, key))
		}
	}
	return out
}

// Chosen is the result of choosing a memory service.
type Chosen struct {
	// Kind is the chosen service, zero when the built-in notes are used alone.
	Kind Kind
	// Missing lists the titles of settings the service still needs, and Lacks says why it cannot run yet.
	Missing []string
	Lacks   string
	// Installed names the program installed during the call.
	Installed string
}

// oneLine removes carriage returns and line feeds from a setting value.
func oneLine(value string) string {
	return strings.ReplaceAll(strings.ReplaceAll(value, "\r", ""), "\n", "")
}

// ErrNoService reports a memory service name no registrant provides.
var ErrNoService = errors.New("no such memory service")

// Choose makes name the external memory service of cfg's profile, or turns external memory off when name is empty. It saves values
// for the service's own settings first, installs the service's program when it is missing, then saves the choice, so a service
// becomes active only once everything it was given is in place.
func (m *Memory) Choose(ctx context.Context, cfg *config.Config, name string, values map[string]string) (Chosen, error) {
	own := m.Own(cfg)
	if Hosted(own) {
		return Chosen{}, errors.New(HostedRefusal)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		if len(values) > 0 {
			return Chosen{}, errors.New("Settings can only be saved for a memory service. Name the service they belong to.")
		}
		if err := own.Change(memoryconfig.Service, ""); err != nil {
			return Chosen{}, fmt.Errorf("Failed to turn off the memory service: %w", err)
		}
		return Chosen{}, nil
	}
	kind, ok := m.KindOf(own, name)
	if !ok {
		return Chosen{}, fmt.Errorf("%w: %s", ErrNoService, name)
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if !slices.Contains(kind.Settings, key) {
			return Chosen{}, fmt.Errorf("%s is not a setting of %s. Its settings are %s.", key, kind.Title, strs.And(kind.Settings))
		}
		// A line break pasted with a key or address would split the secrets file or the setting, so it is dropped.
		if err := own.Change(key, strings.TrimSpace(oneLine(values[key]))); err != nil {
			return Chosen{}, fmt.Errorf("Failed to save %s: %w", key, err)
		}
	}
	var chosen Chosen
	if kind.Program != "" && m.packages != nil {
		if installed, err := m.packages.Installed(kind.Program, false); err != nil || installed == nil {
			if _, err := m.packages.Ensure(ctx, own, kind.Program, packages.Ensuring{Explicit: true}); err != nil {
				return Chosen{}, fmt.Errorf("Failed to install %s for %s, so the memory service was not changed: %w", kind.Program,
					kind.Title, err)
			}
			chosen.Installed = kind.Program
		}
	}
	if err := own.Change(memoryconfig.Service, kind.Name); err != nil {
		return chosen, fmt.Errorf("Failed to save the memory service: %w", err)
	}
	chosen.Kind, chosen.Missing = kind, Missing(own, kind)
	if kind.Lacks != nil {
		chosen.Lacks = kind.Lacks(own)
	}
	return chosen, nil
}

// ProgramReady reports whether kind's program is installed, or kind needs none.
func (m *Memory) ProgramReady(kind Kind) bool {
	if kind.Program == "" || m.packages == nil {
		return kind.Program == ""
	}
	installed, err := m.packages.Installed(kind.Program, false)
	return err == nil && installed != nil
}

// ChosenSaid summarizes a memory service choice and what it still needs.
func ChosenSaid(chosen Chosen) string {
	if chosen.Kind.Name == "" {
		return "Memory uses the built-in notes only. Start a new session for the change to take effect."
	}
	said := "Memory service: " + cmp.Or(chosen.Kind.Title, chosen.Kind.Name) + "."
	if chosen.Installed != "" {
		said += " Installed " + chosen.Installed + "."
	}
	switch {
	case len(chosen.Missing) > 0:
		said += " It still needs " + strs.And(chosen.Missing) + " before it can run."
	case chosen.Lacks != "":
		said += " " + strs.Sentence(chosen.Lacks)
	default:
		said += " Start a new session to use it."
	}
	return said
}

// Unknown explains that no memory service is called name, naming the command that installs it when it is an installable offer.
func (m *Memory) Unknown(ctx context.Context, cfg *config.Config, name string) string {
	for _, offer := range m.Offers(ctx, cfg) {
		switch {
		case offer.Name != name:
		case offer.Off:
			return fmt.Sprintf("%s is installed but turned off. Turn it on with %s, then choose it again.", cmp.Or(offer.Title, offer.Name),
				offer.Install)
		default:
			return fmt.Sprintf("%s is not installed. Install it with %s, then choose it again.", cmp.Or(offer.Title, offer.Name), offer.Install)
		}
	}
	return fmt.Sprintf("There is no memory service named %s. /memory services lists the available services.", name)
}
