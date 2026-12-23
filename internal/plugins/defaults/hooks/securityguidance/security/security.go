package security

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	securityguidanceconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct{}

// Register adds a security check verifying that security guidance is active.
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "security_guidance.off", Title: "Security guidance for agent-written code", Run: off}}
}

// off flags disabled security guidance or excluded rules.
func off(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !guidance.On(cfg) {
		finding := security.Finding{Key: "off", Severity: security.Low, Title: "Security guidance is disabled",
			About: "Security guidance is off, so writes containing eval, shell injection, unsafe deserialization, " +
				"or disabled TLS checks are not flagged.",
			Fix: "Enable Dangerous code in Security guidance settings and unset SECURITY_GUIDANCE_DISABLE in the profile .env."}
		if cfg.GetBool(securityguidanceconfig.Enabled) {
			return []security.Finding{finding}, nil
		}
		finding.Repairs = "Enables Dangerous code."
		finding.Repair = func(context.Context) (string, error) {
			if err := cfg.Set(securityguidanceconfig.Enabled, true); err != nil {
				return "", err
			}
			return "Security guidance now warns on dangerous agent writes.", nil
		}
		return []security.Finding{finding}, nil
	}
	left := cfg.GetStringSlice(securityguidanceconfig.RulesOff)
	if len(left) == 0 {
		return nil, nil
	}
	return []security.Finding{{Key: "left_out", Severity: security.Low, Title: "Disabled security guidance rules",
		About:   "Security guidance skips " + strings.Join(left, ", ") + ", so matching code is not flagged.",
		Fix:     "Re-enable them with /security-guidance rule <name> on or in Security guidance settings.",
		Repairs: "Re-enables all rules.", Repair: func(context.Context) (string, error) {
			if err := cfg.Set(securityguidanceconfig.RulesOff, []string{}); err != nil {
				return "", err
			}
			return "All security guidance rules are enabled again.", nil
		}}}, nil
}
