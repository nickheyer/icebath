package security

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	computeruseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type checks struct{}

// What lets the agent's control of the screen go further than the person meant: no limit at all, a driver no publisher signed, and a driver
// program others can change
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "computeruse.control", Title: "Control of the screen", Run: driver}}
}

func driver(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	if strings.EqualFold(strings.TrimSpace(cfg.GetString(computeruseconfig.PermissionMode)), computeruseconfig.Unrestricted) {
		out = append(out, security.Finding{Key: "unrestricted", Severity: security.High, Title: "The agent controls the whole screen unasked",
			About: "Access of computer use is unrestricted, so the agent clicks and types anywhere, your mail, bank and settings among it, with " +
				"nothing asking you first.",
			Fix:     "Set Access to Standard or Bounded in the settings of computer use.",
			Repairs: "Sets Access to Standard, where the driver asks you as it normally does.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(computeruseconfig.PermissionMode, computeruseconfig.Standard); err != nil {
					return "", err
				}
				return "Access of computer use is Standard now.", nil
			}})
	}
	if cfg.GetBool(computeruseconfig.AllowUnsignedDriver) {
		out = append(out, security.Finding{Key: "unsigned", Severity: security.Medium, Title: "A driver no publisher signed may control the screen",
			About: "Unsigned is on, so a driver program anyone changed is taken as it is, and it controls the screen and what you type.",
			Fix:   "Turn Unsigned off in the settings of computer use, unless you built the driver yourself.", Repairs: "Turns Unsigned off.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(computeruseconfig.AllowUnsignedDriver, false); err != nil {
					return "", err
				}
				return "Only a signed driver controls the screen now.", nil
			}})
	}
	if program := fsx.ExpandHome(strings.TrimSpace(cfg.GetString(computeruseconfig.DriverCommand))); program != "" && fsx.IsFile(program) {
		found, err := security.Swappable(program, "program-", "the driver that controls the screen")
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}
