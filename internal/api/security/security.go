package security

import (
	"context"
	"slices"
	"strings"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
)

type checks struct{}

// Who can reach the agent of a profile over the HTTP API: programs of other computers with its key, and pages of any website a browser
// opens
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "api.reach", Title: "Who can reach the API", Run: reach},
		{Name: "api.websites", Title: "Websites that call the API", Run: websites},
	}
}

// Length of the key icebath makes for the API, under which a key was set by hand
const made = 64

// Whether the API of the profile answers programs on other computers: anyone who reaches the server and holds the key of the profile runs
// the agent, and its commands, as the user
func reach(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	key := cfg.Getenv(serverconfig.APIKeyVariable)
	if !cfg.GetBool(apiconfig.Enabled) || len(key) < serverconfig.APIKeyLength || !security.Listening(cfg.GetString(serverconfig.Address)) {
		return nil, nil
	}
	finding := security.Finding{Severity: security.Medium, Title: "Programs on other computers can run the profile's agent",
		About: "The HTTP API for the profile " + cfg.Profile() + " listens on the server address, which other computers can reach, so any " +
			"program with its key can run the agent and its commands as you.",
		Fix: "Turn Answer programs off in the API settings if no remote program needs it, or restrict the server to this " +
			"computer in /server.",
		Repairs: "Turns Answer programs off for the profile, so the API refuses programs until you turn it on again.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(apiconfig.Enabled, false); err != nil {
				return "", err
			}
			return "The API for the profile " + cfg.Profile() + " now refuses programs.", nil
		}}
	if len(key) < made {
		finding.Severity = security.High
		finding.About += " Its key is shorter than a generated key, so it is easier to guess."
		finding.Fix += " Or remove " + serverconfig.APIKeyVariable + " from the profile's .env, and icebath generates a long key."
	}
	return []security.Finding{finding}, nil
}

// Whether any website may call the API of the profile from a browser: a page open in your browser that learns the key runs the agent
func websites(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	origins := cfg.GetStringSlice(apiconfig.CORSOrigins)
	if !cfg.GetBool(apiconfig.Enabled) || !slices.ContainsFunc(origins, func(o string) bool { return strings.TrimSpace(o) == "*" }) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Any website may call the profile's API",
		About: "Websites in the API settings contains a star, so any website open in a browser on this computer may call the agent, and " +
			"a website that learns the profile's key can run it.",
		Fix:     "List only the websites that need the API under Websites in the API settings.",
		Repairs: "Takes the star out of Websites, keeping the websites listed by name.",
		Repair: func(context.Context) (string, error) {
			kept := slices.DeleteFunc(slices.Clone(origins), func(o string) bool { return strings.TrimSpace(o) == "*" })
			if err := cfg.Set(apiconfig.CORSOrigins, kept); err != nil {
				return "", err
			}
			return "Only the websites listed by name may call the API now.", nil
		}}}, nil
}
