package terminal

import (
	"errors"
	"fmt"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// What a container or cloud sandbox is given, as the profile's settings say
type Resources struct {
	// CPU cores
	CPU float64
	// Megabytes of memory and of disk
	Memory, Disk int
	// The sandbox's files are kept between sessions
	Persistent bool
}

// Resources of the profile's container and cloud sandboxes, or an error naming the setting that holds no number
func SandboxResources(cfg *config.Config) (Resources, error) {
	// A size written that the settings can't take is refused, where the settings would read the default
	if err := tools.Unusable(cfg, terminalconfig.ContainerCPU, terminalconfig.ContainerMemory,
		terminalconfig.ContainerDisk); err != nil {
		return Resources{}, err
	}
	cpu, err := cast.ToFloat64E(cfg.Get(terminalconfig.ContainerCPU))
	if err != nil {
		return Resources{}, unnumbered(cfg, terminalconfig.ContainerCPU, "CPUs", "a number")
	}
	resources := Resources{CPU: cpu, Persistent: cfg.GetBool(terminalconfig.ContainerPersistent)}
	for _, whole := range []struct {
		key, title string
		into       *int
	}{{terminalconfig.ContainerMemory, "Memory", &resources.Memory}, {terminalconfig.ContainerDisk, "Disk", &resources.Disk}} {
		if *whole.into, err = cast.ToIntE(cfg.Get(whole.key)); err != nil {
			return Resources{}, unnumbered(cfg, whole.key, whole.title, "a whole number")
		}
	}
	return resources, nil
}

// Refusal of the setting under the key, which holds no number of the kind it takes: its value said as the settings write it, never with the
// value of a variable it names, and which of the variables it names are not set
func unnumbered(cfg *config.Config, key, title, takes string) error {
	written := cfg.Written(key)
	said := fmt.Sprintf("%s is set to %q, which is not %s.", title, cast.ToString(written), takes)
	if _, setting, ok := cfg.Setting(key); ok {
		if unset := cfg.Unset(setting, written); unset != "" {
			said += " " + unset
		}
	}
	return errors.New(said + " Change it under Advanced in /sandbox.")
}
