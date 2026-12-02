package security

import (
	"context"
	"crypto/fips140"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	bedrockconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	bedrockcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/security"
)

type checks struct {
	providers *provider.Registry
	source    *bedrockcredentials.Source
}

// Registers what makes a Bedrock provider's FIPS hosts less than FIPS: an address that overrides them, and icebath's own cryptography
// outside Go's FIPS 140-3 module
func Register(registry *security.Registry, providers *provider.Registry, source *bedrockcredentials.Source) {
	registry.Register(checks{providers: providers, source: source})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "bedrock.fips_override", Title: "FIPS hosts of AWS Bedrock overridden", Run: c.overridden},
		{Name: "bedrock.fips_module", Title: "icebath's cryptography under FIPS", Run: c.module},
	}
}

// Bedrock providers whose FIPS hosts are asked for, each with the provider's label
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

// Each call of a provider that asks for FIPS hosts which goes to an address a person configured instead, and Claude on Bedrock sent to an
// address of its own
func (c checks) overridden(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, instance := range c.fips(cfg) {
		for _, call := range c.source.Calls(credentials.Of(instance, "")) {
			if call.Err != nil || call.Endpoint.Configured == "" {
				continue
			}
			out = append(out, security.Finding{Key: instance.ID + ":" + call.Title, Severity: security.Medium,
				Title: instance.Label() + " asks for FIPS hosts, but its " + call.Title + " goes to " + call.Endpoint.URL,
				About: call.Endpoint.Configured + " sets that address, and icebath sends to it whatever AWS publishes. Unless it is a FIPS host " +
					"itself, such as a VPC endpoint of one, its TLS is not validated against FIPS 140 and the requests leave the FIPS boundary.",
				Fix: "Make sure the address is a FIPS host, or remove " + call.Endpoint.Configured + " so icebath calls the FIPS host AWS publishes."})
		}
		if base := cfg.Variable(bedrockconfig.ClaudeBaseURLEnv); base != "" {
			out = append(out, security.Finding{Key: instance.ID + ":claude", Severity: security.Medium,
				Title: instance.Label() + " asks for FIPS hosts, but Claude on Bedrock goes to " + base,
				About: "Claude on Bedrock address of the Anthropic messages API sends Claude's requests there over the provider's FIPS host. " +
					"Unless it is a FIPS host itself, its TLS is not validated against FIPS 140.",
				Fix: "Make sure the address is a FIPS host, or clear Claude on Bedrock address in /settings and unset " +
					bedrockconfig.ClaudeBaseURLEnv + "."})
		}
	}
	return out, nil
}

// A provider asks for FIPS hosts while icebath's own side of the connection uses Go's cryptography outside its FIPS 140-3 module
func (c checks) module(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if fips140.Enabled() || len(c.fips(cfg)) == 0 {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "FIPS hosts of AWS are asked, but icebath's cryptography is outside FIPS 140-3 mode",
		About: "AWS's FIPS hosts validate the TLS on their side. icebath's side of each connection, and its signing of requests, uses Go's " +
			"cryptography without its validated FIPS 140-3 module, which a FIPS requirement may also cover.",
		Fix: "Start icebath with GODEBUG=fips140=on in the environment it starts in, so Go's FIPS 140-3 module serves every connection."}}, nil
}
