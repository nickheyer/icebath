package status

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/status"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	// Provider service the status labels come from, the same every client reads.
	service     providerv1connect.ProviderServiceHandler
	providers   *provider.Provider
	credentials *credentials.Credentials
	models      *models.Models
}

func Register(host *status.Status, service providerv1connect.ProviderServiceHandler, p *provider.Provider, c *credentials.Credentials,
	m *models.Models) status.Registrant {
	told := report{service: service, providers: p, credentials: c, models: m}
	host.Register(told)
	return told
}

// Sections returns brief or detailed provider status rows.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	listed, err := r.service.List(ctx, &providerv1.ListRequest{Profile: cfg.Profile()})
	if err != nil {
		return []status.Section{{Name: status.Models, Rows: []status.Row{{Label: "Providers", Value: "Unavailable", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Models, Rows: []status.Row{brief(listed.GetProviders())}}}
	}
	instances := map[string]provider.Instance{}
	for _, instance := range r.providers.Every(cfg) {
		instances[instance.ID] = instance
	}
	look := r.credentials.Look()
	row := status.Row{Label: "Providers", Value: strs.Count(len(listed.GetProviders()), "provider")}
	if off := turnedOff(listed.GetProviders()); off > 0 {
		row.Value += fmt.Sprintf(", %d off", off)
		if off == len(listed.GetProviders()) {
			row.Mark, row.Notes = status.Bad, []string{"All providers are disabled, so no model can respond. Enable one in /providers."}
		}
	}
	if len(listed.GetProviders()) == 0 {
		row.Value, row.Mark = "None yet", status.Warn
		row.Notes = []string{"Add a provider in /providers, or set a provider API key in the profile's .env."}
	}
	for _, message := range listed.GetProviders() {
		row.Rows = append(row.Rows, r.provider(ctx, ask, message, instances[message.GetName()], look))
	}
	return []status.Section{{Name: status.Models, Rows: []status.Row{row}}}
}

// brief summarizes ready, unready, and disabled providers.
func brief(providers []*providerv1.Provider) status.Row {
	var ready []string
	for _, message := range providers {
		if message.GetReady() && !message.GetDisabled() {
			ready = append(ready, message.GetDisplayName())
		}
	}
	off := turnedOff(providers)
	row := status.Row{Label: "Providers", Value: strs.And(ready) + " ready", Mark: status.Good}
	switch {
	case len(providers) == 0:
		row.Value, row.Mark = "None configured. Add a provider in /providers", status.Warn
	case off == len(providers):
		row.Value, row.Mark = "All disabled. Turn one on with /providers enable <provider>", status.Bad
	case len(ready) == 0:
		row.Value, row.Mark = "None ready", status.Bad
	}
	if rest := len(providers) - len(ready) - off; rest > 0 && len(ready) > 0 {
		row.Value += ", " + strs.Agreeing(rest, "other", "is not", "are not")
	}
	if off > 0 && off < len(providers) {
		row.Value += fmt.Sprintf(", %d off", off)
	}
	return row
}

// turnedOff counts disabled providers.
func turnedOff(providers []*providerv1.Provider) int {
	off := 0
	for _, message := range providers {
		if message.GetDisabled() {
			off++
		}
	}
	return off
}

// provider builds the status row for a single provider and its accounts.
func (r report) provider(ctx context.Context, ask status.Ask, message *providerv1.Provider, instance provider.Instance,
	look *credentials.Look) status.Row {
	row := status.Row{Label: message.GetDisplayName(), Value: message.GetState(), Mark: standing(message)}
	off := message.GetDisabled()
	switch {
	case off:
		row.Value = "Off"
		row.Notes = append(row.Notes, "Requests and model lookups skip it until /providers enable "+message.GetName()+" turns it on.")
	case message.GetReady():
		row.Notes = append(row.Notes, strs.Full(message.GetStanding()))
	case message.GetWhy() != "":
		row.Notes = append(row.Notes, strs.Full(message.GetWhy()))
	case message.GetStanding() != "":
		row.Notes = append(row.Notes, strs.Full(message.GetStanding()))
	}
	if message.GetSpec() != message.GetName() {
		row.Rows = append(row.Rows, status.Row{Label: "Kind", Value: message.GetSpec()})
	}
	if address := message.GetBaseUrl(); address != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Address", Value: address})
	}
	if model := message.GetDefaultModel(); model != "" {
		row.Rows = append(row.Rows, status.Row{Label: "Default model", Value: model})
		if speeds, ok := r.speeds(ctx, ask.Config, instance); ok {
			row.Rows = append(row.Rows, speeds)
		}
	}
	for _, account := range message.GetAccounts() {
		row.Rows = append(row.Rows, accountRow(ask.Config, account, instance, look))
	}
	if message.GetOutsideSource() != "" {
		outside := status.Row{Label: "External credentials", Value: "From " + message.GetOutsideSource()}
		if message.GetOutsideOrigin() == providerv1.Origin_ORIGIN_ENVIRONMENT {
			outside.Value, outside.Notes = kept(ask.Config, message.GetOutsideSource())
		}
		if message.GetOutsideUsed() {
			outside.Value += ", in use"
		}
		if credential, ok := look.Credential(credentials.Outside(instance)); ok && instance.ID != "" {
			outside.Secret = credential.APIKey
		}
		row.Rows = append(row.Rows, outside)
	}
	if message.GetHidden() {
		row.Rows = append(row.Rows, status.Row{Label: "Model list", Value: "Hidden", Mark: status.Off})
	}
	// Only inspect disabled providers, and never query them for identity or models.
	deep := ask.Depth == status.Deep && !off
	checked, err := r.service.Status(asking(ctx, deep), &providerv1.StatusRequest{Provider: message.GetName(), Profile: ask.Config.Profile(),
		Check: deep})
	if err == nil {
		for _, detail := range checked.GetDetails() {
			if detail.GetName() != "Address" && detail.GetName() != "Account" && detail.GetName() != "Source" {
				row.Rows = append(row.Rows, status.Row{Label: detail.GetName(), Value: detail.GetValue()})
			}
		}
	}
	if deep && message.GetReady() {
		row.Rows = append(row.Rows, r.answers(ctx, ask, instance))
	}
	return row
}

// speeds builds a status row showing per-million-token pricing for non-normal speed tiers.
func (r report) speeds(ctx context.Context, cfg *config.Config, instance provider.Instance) (status.Row, bool) {
	if !instance.Known || instance.Disabled {
		return status.Row{}, false
	}
	model := r.models.DefaultModel(cfg, instance)
	if model == "" {
		return status.Row{}, false
	}
	spec := instance.Spec
	route := provider.Route{Provider: instance.ID, Spec: spec.Name, Model: model, BaseURL: spec.BaseURL, Address: instance.Address, Mode: spec.Mode,
		Auth: spec.Auth, KeyHeader: spec.KeyHeader, Local: spec.Local, Resolved: &spec}
	facts := r.models.Facts(ctx, cfg, route)
	var said []string
	mark := status.Good
	for _, tier := range facts.Tiers() {
		if facts.TierRefused(spec.Mode, tier) {
			continue
		}
		price, known := r.models.TierPrice(cfg, route, tier)
		in, out := models.PerMillion(price.Input), models.PerMillion(price.Output)
		if !known || in == "" || out == "" {
			said, mark = append(said, provider.TierWord(tier)+" (price unknown)"), status.Warn
			continue
		}
		said = append(said, provider.TierWord(tier)+" "+in+" in and "+out+" out")
	}
	if len(said) == 0 {
		return status.Row{}, false
	}
	row := status.Row{Label: "Speed tiers", Value: strs.Capital(strings.Join(said, ", ")), Mark: mark}
	row.Notes = []string{"Prices per million tokens at each speed tier."}
	return row, true
}

// kept describes where a credential environment variable is configured.
func kept(cfg *config.Config, variable string) (string, []string) {
	if _, ok := cfg.Loaded()[variable]; ok {
		return variable + " in .env", nil
	}
	if origin := cfg.EnvOrigin(variable); origin != "" {
		return variable + " from " + origin, nil
	}
	return variable + " in process environment", []string{"Not in the profile's .env, so background services may not inherit it."}
}

// asking marks ctx for live identity checks when running a deep report.
func asking(ctx context.Context, deep bool) context.Context {
	if deep {
		return credentials.Checking(ctx)
	}
	return ctx
}

// standing maps a provider's state to a status Mark.
func standing(message *providerv1.Provider) status.Mark {
	switch state := message.GetState(); {
	case message.GetDisabled():
		return status.Off
	case message.GetReady():
		return status.Good
	case strings.HasPrefix(state, "Limit reached"):
		return status.Warn
	case state == "Not connected" || state == "Not signed in":
		return status.Off
	}
	return status.Bad
}

// accountRow builds a status row for a provider account.
func accountRow(cfg *config.Config, account *providerv1.Account, instance provider.Instance, look *credentials.Look) status.Row {
	row := status.Row{Label: account.GetTitle(), Value: account.GetState(), Mark: status.Good}
	switch account.GetStatus() {
	case credentials.AtLimit:
		row.Mark = status.Warn
	case credentials.Unavailable, credentials.NeedsSignIn, credentials.Gone:
		row.Mark = status.Bad
	}
	if instance.ID != "" {
		if credential, ok := look.Credential(credentials.Of(instance, account.GetName())); ok {
			row.Secret = credential.APIKey
		}
	}
	if standing := account.GetStanding(); standing != "" {
		row.Notes = append(row.Notes, strs.Full(standing))
	}
	if missing := account.GetMissing(); missing != "" {
		row.Notes = append(row.Notes, strs.Full(missing))
	}
	if reason := account.GetReason(); reason != "" {
		row.Notes = append(row.Notes, "Last provider error: "+strs.Full(reason))
	}
	if variable := account.GetKeyEnv(); variable != "" {
		from, notes := kept(cfg, variable)
		row.Rows = append(row.Rows, status.Row{Label: "Key source", Value: from, Notes: notes})
	}
	if expires := account.GetExpires(); expires != nil {
		row.Rows = append(row.Rows, status.Row{Label: "Sign-in expiry", Value: expires.AsTime().Local().Format(time.DateTime)})
	}
	return row
}

// answers checks whether the provider can list its models.
func (r report) answers(ctx context.Context, ask status.Ask, instance provider.Instance) status.Row {
	// A profile a plugin runs elsewhere reaches its model from there: the address is in its config, which that backend writes.
	if away := ask.Config.Away(); away != nil {
		return status.Row{Label: "Connectivity", Value: "Not checked on this host", Mark: status.Plain, Notes: []string{away.Error()}}
	}
	viewed, err := r.credentials.View(instance, "", "", nil)
	if err != nil {
		return status.Row{Label: "Connectivity", Value: "No", Mark: status.Bad, Notes: []string{strs.Full(err.Error())}}
	}
	// Skip model listing when the provider's listing endpoint rejects valid keys.
	if listingRefuses(instance, viewed.Route) {
		return status.Row{Label: "Connectivity", Value: "Key configured", Mark: status.Good,
			Notes: []string{"Model listing rejects valid keys, so connectivity check was skipped."}}
	}
	catalog := r.models.Catalog(ctx, ask.Config, viewed.Route, true)
	switch unlisted := catalog.Unlisted; {
	case len(catalog.IDs) > 0 && !catalog.StandIn:
		return status.Row{Label: "Connectivity", Value: "Connected, lists " + strs.Count(len(catalog.IDs), "model"), Mark: status.Good}
	case unlisted != nil && unlisted.Status != 0:
		return status.Row{Label: "Connectivity", Value: fmt.Sprintf("Model listing failed: HTTP %d", unlisted.Status),
			Mark: status.Bad}
	case unlisted != nil && unlisted.Err != nil:
		return status.Row{Label: "Connectivity", Value: "Unreachable", Mark: status.Bad, Notes: []string{strs.Full(unlisted.Err.Error())}}
	}
	return status.Row{Label: "Connectivity", Value: "No model list available", Mark: status.Plain}
}

// listingRefuses reports whether the route has a credential for a kind with a model listing endpoint that rejects valid keys.
func listingRefuses(instance provider.Instance, route provider.Route) bool {
	keyed := strings.TrimSpace(route.APIKey) != "" || route.Token != nil || route.Sign != nil
	return instance.Spec.ListingRefusesKey && keyed
}
