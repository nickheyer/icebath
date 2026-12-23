package status

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	bedrockconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	bedrockcredentials "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/status"
)

type report struct {
	providers *provider.Registry
	source    *bedrockcredentials.Source
}

// Register registers the Bedrock endpoint status section.
func Register(registry *status.Registry, providers *provider.Registry, source *bedrockcredentials.Source) {
	registry.Register(report{providers: providers, source: source})
}

// Sections reports AWS endpoint routing and FIPS/dual-stack choices for each Bedrock provider.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	if ask.Depth == status.Brief {
		return nil
	}
	var rows []status.Row
	for _, instance := range r.providers.Instances(ask.Config) {
		if instance.Spec.Name != bedrockconfig.Name {
			continue
		}
		acctName := ""
		if len(instance.Accounts) > 0 {
			acctName = instance.Accounts[0]
		}
		account := credentials.Of(instance, acctName)
		row := status.Row{Label: instance.Label() + " hosts"}
		choice, err := r.source.Choice(account)
		if err != nil {
			row.Value, row.Mark, row.Notes = "Invalid configuration", status.Bad, []string{err.Error()}
			rows = append(rows, row)
			continue
		}
		var asked []string
		if choice.FIPS {
			asked = append(asked, "FIPS")
		}
		if choice.DualStack {
			asked = append(asked, "dual-stack")
		}
		row.Value, row.Mark = "Ordinary", status.Plain
		if len(asked) > 0 {
			row.Value = strings.Join(asked, " and ")
		}
		for _, from := range []struct{ what, by string }{{"FIPS", choice.FIPSFrom}, {"Dual-stack", choice.DualStackFrom}} {
			if from.by != "" {
				row.Notes = append(row.Notes, from.what+" set by "+from.by+".")
			}
		}
		for _, call := range r.source.Calls(account) {
			sub := status.Row{Label: strings.ToUpper(call.Title[:1]) + call.Title[1:]}
			switch {
			case call.Err != nil:
				sub.Value, sub.Mark, sub.Notes = "Unavailable", status.Bad, []string{call.Err.Error()}
				row.Mark = status.Bad
			case call.Endpoint.Configured != "":
				sub.Value, sub.Notes = call.Endpoint.URL, []string{"Set by " + call.Endpoint.Configured + "."}
			default:
				sub.Value = call.Endpoint.URL
			}
			row.Rows = append(row.Rows, sub)
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil
	}
	return []status.Section{{Name: status.Models, Rows: rows}}
}
