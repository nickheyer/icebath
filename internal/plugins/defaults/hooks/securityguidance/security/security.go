package security

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	securityguidanceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/guidance"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct{}

// Whether anything warns of dangerous code the agent writes
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "security_guidance.off", Title: "What warns of dangerous code the agent writes", Run: off}}
}

// Whether security guidance is off, so nothing hands the agent guidance on eval of input, shell commands built from strings, unsafe loads
// and the like it writes; or on with patterns left out
func off(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !guidance.On(cfg) {
		finding := security.Finding{Key: "off", Severity: security.Low, Title: "Nothing warns of dangerous code the agent writes",
			About: "Security guidance is off, so code with eval of input, shell commands built from strings, unsafe loads of untrusted data " +
				"or TLS checks turned off goes into files with no word to the agent.",
			Fix: "Turn on Warn of dangerous code in the Security guidance settings, and unset SECURITY_GUIDANCE_DISABLE in the profile's .env."}
		if cfg.GetBool(securityguidanceconfig.Enabled) {
			return []security.Finding{finding}, nil
		}
		finding.Repairs = "Turns on Warn of dangerous code."
		finding.Repair = func(context.Context) (string, error) {
			if err := cfg.Set(securityguidanceconfig.Enabled, true); err != nil {
				return "", err
			}
			return "Security guidance warns of dangerous code the agent writes from now on.", nil
		}
		return []security.Finding{finding}, nil
	}
	left := cfg.GetStringSlice(securityguidanceconfig.RulesOff)
	if len(left) == 0 {
		return nil, nil
	}
	return []security.Finding{{Key: "left_out", Severity: security.Low, Title: "Patterns of dangerous code that never warn",
		About:   "Security guidance leaves out " + strings.Join(left, ", ") + ", so code that holds them goes into files with no word to the agent.",
		Fix:     "Turn them on again in the Security guidance settings, or on its screen.",
		Repairs: "Turns every pattern on again.", Repair: func(context.Context) (string, error) {
			if err := cfg.Set(securityguidanceconfig.RulesOff, []string{}); err != nil {
				return "", err
			}
			return "Every pattern of security guidance warns again.", nil
		}}}, nil
}
