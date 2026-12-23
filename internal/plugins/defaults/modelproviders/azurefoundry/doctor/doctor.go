package doctor

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	azurefoundryconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/config"
	azurefoundrycredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// entraWait bounds one token acquisition through the Microsoft Entra ID credential chain.
const entraWait = 10 * time.Second

// entraFix is the hint shown when no source of the credential chain answers.
const entraFix = "Run az login, set AZURE_TENANT_ID, AZURE_CLIENT_ID and AZURE_CLIENT_SECRET, or attach a managed identity."

type checks struct {
	providers *provider.Registry
	source    *azurefoundrycredentials.Source
}

// Register adds the Microsoft Entra ID token check for Azure Foundry accounts that sign in with Entra ID.
func Register(registry *doctor.Registry, providers *provider.Registry, source *azurefoundrycredentials.Source) {
	registry.Register(checks{providers: providers, source: source})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: azurefoundryconfig.Name + ".entra", Title: "Microsoft Entra ID tokens", Area: doctor.AreaModels, Order: 15,
		Reach: doctor.Online, Limit: time.Minute, Run: c.entra}}
}

// entra acquires a token for every Azure Foundry account that signs in with Microsoft Entra ID, through the credential chain requests use,
// and reports which source answered and for which scope. Accounts that use an API key are skipped.
func (c checks) entra(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, instance := range c.providers.Instances(cfg) {
		if instance.Spec.Name != azurefoundryconfig.Name || instance.Disabled {
			continue
		}
		names := instance.Accounts
		if len(names) == 0 {
			names = []string{""}
		}
		for _, name := range names {
			account := credentials.Of(instance, name)
			if azurefoundrycredentials.Mode(account) != azurefoundryconfig.EntraID {
				continue
			}
			who := instance.Label()
			if name != "" {
				who += " account " + instance.AccountTitle(name)
			}
			answered, scope, err := c.source.Entra(ctx, account, entraWait)
			if err != nil {
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: who + " cannot get a Microsoft Entra ID token", Detail: doctor.Said(err),
					Key: instance.ID + ":" + name, Fix: entraFix})
				continue
			}
			out = append(out, doctor.Finding{Status: doctor.Good, Text: who + " gets Microsoft Entra ID tokens from " + answered,
				Detail: "Scope " + scope})
		}
	}
	return out, nil
}
