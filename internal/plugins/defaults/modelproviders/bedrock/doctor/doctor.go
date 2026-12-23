package doctor

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/credentials/aws"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	bedrockconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	bedrockcredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

type checks struct {
	providers *provider.Registry
	source    *bedrockcredentials.Source
}

// Register adds the AWS Bedrock endpoint reachability check.
func Register(registry *doctor.Registry, providers *provider.Registry, source *bedrockcredentials.Source) {
	registry.Register(checks{providers: providers, source: source})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "bedrock.hosts", Title: "AWS Bedrock hosts", Area: doctor.AreaModels, Order: 64, Reach: doctor.Online,
		Limit: 30 * time.Second, Run: c.hosts}}
}

// hosts checks reachability and proxy/FIPS configuration for every AWS endpoint used by Bedrock providers.
func (c checks) hosts(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	asked := 0
	for _, instance := range c.providers.Instances(cfg) {
		if instance.Spec.Name != bedrockconfig.Name {
			continue
		}
		asked++
		acctName := ""
		if len(instance.Accounts) > 0 {
			acctName = instance.Accounts[0]
		}
		account := credentials.Of(instance, acctName)
		choice, err := c.source.Choice(account)
		if err != nil {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: instance.Label() + " cannot resolve AWS endpoint configuration",
				Detail: doctor.Said(err), Key: instance.ID + ":choice", Fix: "Configure FIPS and dual-stack settings in /providers, " +
					"or fix the reported AWS variable or profile key."})
			continue
		}
		for _, call := range c.source.Calls(account) {
			key := instance.ID + ":" + call.Title
			if call.Err != nil {
				status := doctor.Fail
				if call.Title == bedrockcredentials.ControlPlane {
					status = doctor.Warn
				}
				out = append(out, doctor.Finding{Status: status, Text: instance.Label() + " " + call.Title + " endpoint could not be resolved",
					Detail: doctor.Said(call.Err), Key: key, Fix: "Resolve the reported error in /providers or your AWS settings."})
				continue
			}
			at := call.Endpoint
			if choice.FIPS && at.Configured != "" {
				out = append(out, doctor.Finding{Status: doctor.Note, Text: instance.Label() + " has FIPS enabled, but " + call.Title +
					" routes to " + at.URL + " via " + at.Configured, Key: key + ":configured",
					Fix: "Verify that address is a FIPS endpoint, or remove " + at.Configured + " to use the published AWS FIPS endpoint."})
			}
			if through := proxied(cfg, at); through != "" {
				out = append(out, doctor.Finding{Status: doctor.Note, Text: at.Host() + " routes through the proxy, whereas " + through + " would bypass it",
					Detail: "NO_PROXY matches the standard AWS domain but not the dual-stack domain", Key: key + ":proxy",
					Fix: "Add ." + aws.PartitionOf(at.Region).DualStackSuffix + " to NO_PROXY to bypass the proxy for AWS dual-stack endpoints."})
			}
			if _, _, err := doctor.Probe(ctx, cfg, http.MethodGet, at.URL+"/", nil, nil); err != nil {
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: instance.Label() + " " + call.Title + " is unreachable at " + at.Host(),
					Detail: doctor.Said(err), Key: key + ":answer",
					Fix: "Check your network and proxy settings, or verify the region and FIPS/dual-stack options in /providers."})
				continue
			}
			out = append(out, doctor.Finding{Status: doctor.Good, Text: instance.Label() + " " + call.Title + " is reachable at " + at.Host(),
				Detail: at.Variant.String(), Key: key + ":good"})
		}
		if choice.FIPS {
			if base := cfg.Variable(bedrockconfig.MessagesBaseURLEnv); base != "" {
				out = append(out, doctor.Finding{Status: doctor.Note, Text: instance.Label() + " has FIPS enabled, but Anthropic Messages " +
					"requests route to " + base, Detail: "Set by " + bedrockconfig.MessagesBaseURLEnv, Key: instance.ID + ":messages",
					Fix: "Verify that address is a FIPS endpoint, or clear the Anthropic Messages Bedrock URL in /settings."})
			}
		}
	}
	if asked > 0 && !slices.ContainsFunc(out, doctor.Finding.Wrong) {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "All configured AWS Bedrock endpoints are reachable"})
	}
	return out, nil
}

// proxied returns the standard hostname if at is a dual-stack endpoint routed through the proxy when standard would bypass it.
func proxied(cfg *config.Config, at aws.Endpoint) string {
	if at.Configured != "" || !at.Variant.DualStack {
		return ""
	}
	ordinary, err := aws.Resolve(at.Service, at.Region, aws.Choice{Variant: aws.Variant{FIPS: at.Variant.FIPS}}, "", "")
	if err != nil {
		ordinary = aws.Endpoint{URL: "https://" + at.Service.Prefix + "." + at.Region + "." + aws.Suffix(at.Region)}
	}
	through := func(address string) bool {
		request, err := http.NewRequest(http.MethodGet, address, nil)
		if err != nil {
			return false
		}
		proxy, err := httpx.Proxy(cfg.Getenv)(request)
		return err == nil && proxy != nil
	}
	if through(at.URL) && !through(ordinary.URL) {
		return ordinary.Host()
	}
	return ""
}
