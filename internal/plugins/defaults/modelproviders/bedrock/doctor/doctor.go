package doctor

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/credentials/aws"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	bedrockconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	bedrockcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

type checks struct {
	providers *provider.Registry
	source    *bedrockcredentials.Source
}

// Register adds the check for every AWS address that the profile's Bedrock providers call.
func Register(registry *doctor.Registry, providers *provider.Registry, source *bedrockcredentials.Source) {
	registry.Register(checks{providers: providers, source: source})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "bedrock.hosts", Title: "AWS Bedrock hosts", Area: doctor.AreaModels, Order: 64, Reach: doctor.Online,
		Limit: 30 * time.Second, Run: c.hosts}}
}

// hosts checks each of the profile's Bedrock providers: every AWS address it calls, the runtime, the control plane and the sign-in
// services behind its keys, resolved with FIPS and dual-stack as asked, and whether it answers. An address the user configured while FIPS
// is asked, and a dual-stack host the proxy rules send through the proxy where the ordinary one would not go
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
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: instance.Label() + " can't tell which hosts of AWS to call",
				Detail: doctor.Said(err), Key: instance.ID + ":choice", Fix: "Set FIPS hosts and Dual-stack hosts of the provider in /providers, " +
					"or correct the AWS variable or AWS profile key the detail names."})
			continue
		}
		for _, call := range c.source.Calls(account) {
			key := instance.ID + ":" + call.Title
			if call.Err != nil {
				status := doctor.Fail
				if call.Title == bedrockcredentials.ControlPlane {
					status = doctor.Warn
				}
				out = append(out, doctor.Finding{Status: status, Text: instance.Label() + "'s " + call.Title + " can't be called",
					Detail: doctor.Said(call.Err), Key: key, Fix: "Resolve the reported error in /providers or your AWS settings."})
				continue
			}
			at := call.Endpoint
			if choice.FIPS && at.Configured != "" {
				out = append(out, doctor.Finding{Status: doctor.Note, Text: instance.Label() + " asks for FIPS hosts, but its " + call.Title +
					" goes to " + at.URL + " as " + at.Configured + " sets", Key: key + ":configured",
					Fix: "Make sure that address is a FIPS host, or remove " + at.Configured + " so icebath calls the FIPS host AWS publishes."})
			}
			if through := proxied(cfg, at); through != "" {
				out = append(out, doctor.Finding{Status: doctor.Note, Text: at.Host() + " goes through the proxy, while " + through + " would not",
					Detail: "NO_PROXY lists AWS's ordinary domain but not its dual-stack domain", Key: key + ":proxy",
					Fix: "Add ." + aws.PartitionOf(at.Region).DualStackSuffix + " to NO_PROXY if requests to AWS should not go through the proxy."})
			}
			if _, _, err := doctor.Probe(ctx, cfg, http.MethodGet, at.URL+"/", nil, nil); err != nil {
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: instance.Label() + "'s " + call.Title + " does not answer at " + at.Host(),
					Detail: doctor.Said(err), Key: key + ":answer",
					Fix: "Check your network and proxy, or the region and the FIPS and dual-stack hosts of the provider in /providers."})
				continue
			}
			out = append(out, doctor.Finding{Status: doctor.Good, Text: instance.Label() + "'s " + call.Title + " answers at " + at.Host(),
				Detail: at.Variant.String(), Key: key + ":good"})
		}
		if choice.FIPS {
			if base := cfg.Variable(bedrockconfig.MessagesBaseURLEnv); base != "" {
				out = append(out, doctor.Finding{Status: doctor.Note, Text: instance.Label() + " asks for FIPS hosts, but its Anthropic Messages " +
					"requests go to " + base, Detail: "Set by " + bedrockconfig.MessagesBaseURLEnv, Key: instance.ID + ":messages",
					Fix: "Make sure that address is a FIPS host, or clear the Anthropic Messages API's Bedrock URL in /settings."})
			}
		}
	}
	if asked > 0 && !slices.ContainsFunc(out, doctor.Finding.Wrong) {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Every host of AWS the Bedrock providers call answers"})
	}
	return out, nil
}

// The ordinary host of the same service and region when the address is a dual-stack host that the profile's proxy rules send through the
// proxy and the ordinary host would not be sent through it. Empty otherwise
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
