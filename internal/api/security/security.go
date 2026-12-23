package security

import (
	"context"
	"slices"
	"strings"

	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
)

type checks struct{}

// Register adds HTTP API exposure and CORS security checks.
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "api.reach", Title: "Remote API access", Run: reach},
		{Name: "api.websites", Title: "Allowed CORS origins", Run: websites},
	}
}

// Minimum length for an auto-generated API key. A shorter key is one somebody set by hand.
const made = 64

// reach checks whether the profile's HTTP API is exposed on a non-loopback address or uses a short manual API key.
func reach(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	key := cfg.Getenv(serverconfig.APIKeyVariable)
	if !cfg.GetBool(apiconfig.Enabled) || len(key) < serverconfig.APIKeyLength || !security.Listening(cfg.GetString(serverconfig.Address)) {
		return nil, nil
	}
	finding := security.Finding{Severity: security.Medium, Title: "Remote clients can run the profile's agent",
		About: "The HTTP API for profile " + cfg.Profile() + " listens on a network-accessible server address, so any " +
			"client with its API key can run the agent and execute commands as you.",
		Fix:     "Disable the API in /settings api if remote access is unnecessary, or bind the server to loopback in /settings server.",
		Repairs: "Disables the HTTP API for this profile until re-enabled.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(apiconfig.Enabled, false); err != nil {
				return "", err
			}
			return "Disabled the HTTP API for profile " + cfg.Profile() + ".", nil
		}}
	if len(key) < made {
		finding.Severity = security.High
		finding.About += " The API key is shorter than a generated 64-character key and easier to guess."
		finding.Fix += " You can also remove " + serverconfig.APIKeyVariable + " from the profile's .env so icebath generates a longer key."
	}
	return []security.Finding{finding}, nil
}

// websites checks whether wildcard CORS origins allow any browser page to call the profile's API.
func websites(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	origins := cfg.GetStringSlice(apiconfig.CORSOrigins)
	if !cfg.GetBool(apiconfig.Enabled) || !slices.ContainsFunc(origins, func(o string) bool { return strings.TrimSpace(o) == "*" }) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Medium, Title: "Any website can call the profile's API",
		About: "Allowed origins in /settings api includes \"*\", allowing any open browser page that obtains the profile's API key " +
			"to call the agent.",
		Fix:     "List only specific trusted origins under Allowed origins in /settings api.",
		Repairs: "Removes \"*\" from Allowed origins while keeping explicitly listed origins.",
		Repair: func(context.Context) (string, error) {
			kept := slices.DeleteFunc(slices.Clone(origins), func(o string) bool { return strings.TrimSpace(o) == "*" })
			if err := cfg.Set(apiconfig.CORSOrigins, kept); err != nil {
				return "", err
			}
			return "Removed the wildcard origin. Only explicitly listed origins may call the API.", nil
		}}}, nil
}
