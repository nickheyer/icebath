package security

import (
	"context"
	"crypto/fips140"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	bedrockconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	bedrockcredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

type checks struct {
	providers *provider.Registry
	source    *bedrockcredentials.Source
}

// Register registers Bedrock FIPS compliance security checks.
func Register(registry *security.Registry, providers *provider.Registry, source *bedrockcredentials.Source) {
	registry.Register(checks{providers: providers, source: source})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "bedrock.fips_override", Title: "AWS Bedrock FIPS endpoints overridden", Run: c.overridden},
		{Name: "bedrock.fips_module", Title: "icebath cryptography outside FIPS mode", Run: c.module},
	}
}

// fips returns Bedrock provider instances with FIPS enabled.
func (c checks) fips(cfg *config.Config) []provider.Instance {
	var out []provider.Instance
	for _, instance := range c.providers.Instances(cfg) {
		if instance.Spec.Name != bedrockconfig.Name {
			continue
		}
		if choice, err := c.source.Choice(credentials.Of(instance, "")); err == nil && choice.FIPS {
			out = append(out, instance)
		}
	}
	return out
}

// overridden reports calls from FIPS-enabled providers routed to custom endpoints.
func (c checks) overridden(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, instance := range c.fips(cfg) {
		for _, call := range c.source.Calls(credentials.Of(instance, "")) {
			if call.Err != nil || call.Endpoint.Configured == "" {
				continue
			}
			out = append(out, security.Finding{Key: instance.ID + ":" + call.Title, Severity: security.Medium,
				Title: instance.Label() + " has FIPS enabled, but " + call.Title + " routes to " + call.Endpoint.URL,
				About: call.Endpoint.Configured + " overrides the published AWS endpoint. Unless that address is a FIPS endpoint " +
					"(such as a FIPS VPC endpoint), its TLS is not FIPS 140 validated and traffic leaves the FIPS boundary.",
				Fix: "Verify the address is a FIPS endpoint, or remove " + call.Endpoint.Configured + " to use the published AWS FIPS endpoint."})
		}
		if base := cfg.Variable(bedrockconfig.MessagesBaseURLEnv); base != "" {
			out = append(out, security.Finding{Key: instance.ID + ":messages", Severity: security.Medium,
				Title: instance.Label() + " has FIPS enabled, but Anthropic Messages requests route to " + base,
				About: "The Anthropic Messages Bedrock URL routes requests to this custom address instead of the provider's " +
					"FIPS endpoint. Unless that address is a FIPS endpoint, its TLS is not FIPS 140 validated.",
				Fix: "Verify the address is a FIPS endpoint, or clear the Anthropic Messages Bedrock URL in /settings and unset " +
					bedrockconfig.MessagesBaseURLEnv + "."})
		}
	}
	return out, nil
}

// module warns when FIPS endpoints are enabled while icebath runs without Go FIPS 140-3 mode.
func (c checks) module(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if fips140.Enabled() || len(c.fips(cfg)) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "AWS FIPS endpoints are enabled, but icebath cryptography is not in FIPS 140-3 mode",
		About: "AWS FIPS endpoints validate TLS on the server side, while icebath client TLS and request signing use Go's " +
			"non-FIPS cryptography module unless FIPS 140-3 mode is enabled.",
		Fix: "Start icebath with GODEBUG=fips140=on so Go's FIPS 140-3 module handles all cryptographic operations."}}, nil
}
