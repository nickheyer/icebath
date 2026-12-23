package terminal

import (
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	buzzconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/buzz/config"
	buzzgateway "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/buzz/gateway"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// prefix marks the Buzz credentials and options a Buzz agent's own buzz CLI reads.
const prefix = "BUZZ_"

// managedAgent is set only by Buzz Desktop's managed-agent harness on the process it starts, which then acts for Buzz as a whole.
const managedAgent = "BUZZ_MANAGED_AGENT"

// registrant hands the Buzz account's credentials to the commands of Buzz sessions on this computer, so the agent can operate the buzz
// CLI its platform expects. Sessions of every other platform keep them withheld.
type registrant struct{}

func Register(registry *terminal.Registry) {
	registry.Register(registrant{})
}

func (registrant) Backends() []terminal.Backend { return nil }

// Entitles returns every BUZZ_ variable the Buzz settings declare or the profile environment holds, kept out of the shared shell snapshot
// whether or not a session receives them.
func (registrant) Entitles(cfg *config.Config) []string {
	var names []string
	add := func(name string) {
		if strings.HasPrefix(strings.ToUpper(name), prefix) && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if section, ok := cfg.Section(buzzconfig.Key); ok {
		for _, setting := range section.Settings {
			for _, name := range setting.Env {
				add(name)
			}
		}
	}
	for name := range cfg.Environ() {
		add(name)
	}
	slices.Sort(names)
	return names
}

// Entitled returns the Buzz variables of the profile environment and the account's sign-in values for a command of a Buzz session, or of
// any session when Buzz Desktop's managed-agent harness started this process. It returns nothing otherwise.
func (registrant) Entitled(cfg *config.Config, platform string) map[string]string {
	if managed, _ := cfg.LookupProcess(managedAgent); strings.TrimSpace(managed) == "" && !strings.EqualFold(platform, buzzconfig.Name) {
		return nil
	}
	out := map[string]string{}
	for name, value := range cfg.Environ() {
		if strings.HasPrefix(strings.ToUpper(name), prefix) {
			out[name] = value
		}
	}
	maps.Copy(out, buzzgateway.Signing(cfg))
	return out
}
