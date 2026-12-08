package status

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/credentials"
	bedrockconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/config"
	bedrockcredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/bedrock/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/status"
)

type report struct {
	providers *provider.Registry
	source    *bedrockcredentials.Source
}

// Where the Bedrock providers of the profile send their calls
func Register(registry *status.Registry, providers *provider.Registry, source *bedrockcredentials.Source) {
	registry.Register(report{providers: providers, source: source})
}

// Each Bedrock provider of the profile in the full report: whether its calls go to FIPS and dual-stack hosts and who asked so, and the
// address of AWS each of its calls goes to, one it can't use marked with why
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
			row.Value, row.Mark, row.Notes = "Can't be told", status.Bad, []string{err.Error()}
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
				row.Notes = append(row.Notes, from.what+" is set by "+from.by+".")
			}
		}
		for _, call := range r.source.Calls(account) {
			sub := status.Row{Label: strings.ToUpper(call.Title[:1]) + call.Title[1:]}
			switch {
			case call.Err != nil:
				sub.Value, sub.Mark, sub.Notes = "Not called", status.Bad, []string{call.Err.Error()}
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
