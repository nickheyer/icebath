package security

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	computeruseconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type checks struct{}

// Register adds security checks for unrestricted computer use access, unsigned drivers, and writable driver binaries.
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "computeruse.control", Title: "Control of the screen", Run: driver}}
}

func driver(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	if strings.EqualFold(strings.TrimSpace(cfg.GetString(computeruseconfig.PermissionMode)), computeruseconfig.Unrestricted) {
		out = append(out, security.Finding{Key: "unrestricted", Severity: security.High, Title: "Unrestricted screen control without approval",
			About:   "Computer use access is unrestricted; the agent can click and type anywhere without confirmation.",
			Fix:     "Set Access to Standard or Bounded in computer use settings.",
			Repairs: "Sets Access to Standard so sensitive actions require confirmation.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(computeruseconfig.PermissionMode, computeruseconfig.Standard); err != nil {
					return "", err
				}
				return "Computer use access set to Standard.", nil
			}})
	}
	if cfg.GetBool(computeruseconfig.AllowUnsignedDriver) {
		out = append(out, security.Finding{Key: "unsigned", Severity: security.Medium, Title: "Unsigned computer use driver enabled",
			About:   "Allowing unsigned drivers permits modified binaries to control your screen and input.",
			Fix:     "Disable Unsigned in computer use settings unless running a locally built driver.",
			Repairs: "Turns Unsigned off.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(computeruseconfig.AllowUnsignedDriver, false); err != nil {
					return "", err
				}
				return "Unsigned drivers disabled.", nil
			}})
	}
	if program := cfg.GetPath(computeruseconfig.DriverCommand); program != "" && fsx.IsFile(program) {
		found, err := security.Swappable(program, "program-", "the driver that controls the screen")
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}
