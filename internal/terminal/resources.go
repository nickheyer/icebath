package terminal

import (
	"errors"
	"fmt"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Resources configures CPU, memory, disk, and persistence for a container or cloud sandbox.
type Resources struct {
	// CPU cores
	CPU float64
	// Memory and disk limits in megabytes.
	Memory, Disk int
	// Persistent preserves sandbox files between sessions.
	Persistent bool
}

// SandboxResources returns the configured container or cloud sandbox resources, or an error if any numeric setting is invalid.
func SandboxResources(cfg *config.Config) (Resources, error) {
	// Reject invalid values instead of falling back to defaults.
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

// unnumbered returns a config error using the raw written value and listing any unset variables.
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
