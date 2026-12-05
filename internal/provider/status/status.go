package status

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/status"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	// The service of the providers, whose words for how each stands every screen and command uses
	service     providerv1connect.ProviderServiceHandler
	providers   *provider.Provider
	credentials *credentials.Credentials
	models      *models.Models
}

func Register(host *status.Status, service providerv1connect.ProviderServiceHandler, p *provider.Provider, c *credentials.Credentials,
	m *models.Models) {
	host.Register(report{service: service, providers: p, credentials: c, models: m})
}

// The providers of the profile: those ready in the brief report, and each with how it stands, its accounts and their keys and what it signs
// in as in the full one. The deep one asks each that is ready for its models and who its sign-in is
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	listed, err := r.service.List(ctx, &providerv1.ListRequest{Profile: cfg.Profile()})
	if err != nil {
		return []status.Section{{Name: status.Models, Rows: []status.Row{{Label: "Providers", Value: "Can't be read", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Models, Rows: []status.Row{brief(listed.GetProviders())}}}
	}
	instances := map[string]provider.Instance{}
	for _, instance := range r.providers.Instances(cfg) {
		instances[instance.ID] = instance
	}
	look := r.credentials.Look()
	row := status.Row{Label: "Providers", Value: strs.Count(len(listed.GetProviders()), "provider")}
	if len(listed.GetProviders()) == 0 {
		row.Value, row.Mark = "None yet", status.Warn
		row.Notes = []string{"Add a provider in /providers, or put a provider API key in the profile's .env."}
	}
	for _, message := range listed.GetProviders() {
		row.Rows = append(row.Rows, r.provider(ctx, ask, message, instances[message.GetName()], look))
	}
	return []status.Section{{Name: status.Models, Rows: []status.Row{row}}}
}

// brief returns the brief report's row: the ready providers, and the count of providers that are not ready.
func brief(providers []*providerv1.Provider) status.Row {
	var ready []string
	for _, message := range providers {
		if message.GetReady() {
			ready = append(ready, message.GetDisplayName())
		}
	}
	row := status.Row{Label: "Providers", Value: strs.And(ready) + " ready", Mark: status.Good}
	switch {
	case len(providers) == 0:
		row.Value, row.Mark = "None yet, add a provider in /providers", status.Warn
	case len(ready) == 0:
		row.Value, row.Mark = "None ready", status.Bad
	}
	if rest := len(providers) - len(ready); rest > 0 && len(ready) > 0 {
		row.Value += ", " + strs.Agreeing(rest, "other", "is not", "are not")
	}
	return row
}

// Row of one provider: how it stands as every screen says it, its address and default model, each account with its key, the credential found
// outside its accounts, and what it signs in with. At the deep depth whether it lists its models and who its sign-in is
func (r report) provider(ctx context.Context, ask status.Ask, message *providerv1.Provider, instance provider.Instance,
	look *credentials.Look) status.Row {
	row := status.Row{Label: message.GetDisplayName(), Value: message.GetState(), Mark: standing(message)}
	switch {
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
	checked, err := r.service.Status(r.asking(ctx, ask), &providerv1.StatusRequest{Provider: message.GetName(), Profile: ask.Config.Profile(),
		Check: ask.Depth == status.Deep})
	if err == nil {
		for _, detail := range checked.GetDetails() {
			if detail.GetName() != "Address" && detail.GetName() != "Account" && detail.GetName() != "Source" {
				row.Rows = append(row.Rows, status.Row{Label: detail.GetName(), Value: detail.GetValue()})
			}
		}
	}
	if ask.Depth == status.Deep && message.GetReady() {
		row.Rows = append(row.Rows, r.answers(ctx, ask, instance))
	}
	return row
}

// speeds returns the speed tiers that a source lists for the provider's default model beside the normal one, each with what a million
// tokens in and out cost at that tier, as a request the tier served is billed. A tier the provider refused for the model is left out. It
// returns false when no tier is listed.
func (r report) speeds(ctx context.Context, cfg *config.Config, instance provider.Instance) (status.Row, bool) {
	if !instance.Known {
		return status.Row{}, false
	}
	model := r.models.DefaultModel(cfg, instance)
	if model == "" {
		return status.Row{}, false
	}
	spec := instance.Spec
	route := provider.Route{Provider: instance.ID, Spec: spec.Name, Model: model, BaseURL: spec.BaseURL, Address: instance.Address, Mode: spec.Mode,
		Auth: spec.Auth, Local: spec.Local, Resolved: &spec}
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
			said, mark = append(said, provider.TierWord(tier)+" at a price not known"), status.Warn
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

// Where the variable a key is read from is set for the profile, in words, and a note when only the environment icebath started with sets
// it, which an icebath started another way, such as by a service, may not have
func kept(cfg *config.Config, variable string) (string, []string) {
	if _, ok := cfg.Dotenv()[variable]; ok {
		return variable + " in .env", nil
	}
	if origin := cfg.EnvOrigin(variable); origin != "" {
		return variable + " from " + origin, nil
	}
	return variable + " in the environment icebath started with", []string{"It is not in the profile's .env, so an icebath started " +
		"another way, such as by a service, may not have it."}
}

// Context of a look at a provider's sign-in, which the deep report lets ask the provider who the sign-in is
func (r report) asking(ctx context.Context, ask status.Ask) context.Context {
	if ask.Depth == status.Deep {
		return credentials.Checking(ctx)
	}
	return ctx
}

// Mark of a provider by how it stands: ready, held back by a limit, set up and not ready, or not usable at all
func standing(message *providerv1.Provider) status.Mark {
	switch state := message.GetState(); {
	case message.GetReady():
		return status.Good
	case strings.HasPrefix(state, "Limit reached"):
		return status.Warn
	case state == "Not connected" || state == "Not signed in":
		return status.Off
	}
	return status.Bad
}

// Row of one account: how it stands, its key by its ends and the variable it is read from, and why it has no credential when it has none
func accountRow(cfg *config.Config, account *providerv1.Account, instance provider.Instance, look *credentials.Look) status.Row {
	row := status.Row{Label: account.GetTitle(), Value: account.GetState(), Mark: status.Good}
	switch account.GetStatus() {
	case credentials.Limited:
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
		row.Notes = append(row.Notes, "The provider last said: "+strs.Full(reason))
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

// Row saying whether the provider lists its models when asked now, and how many
func (r report) answers(ctx context.Context, ask status.Ask, instance provider.Instance) status.Row {
	viewed, err := r.credentials.View(instance, "", "", nil)
	if err != nil {
		return status.Row{Label: "Connectivity", Value: "No", Mark: status.Bad, Notes: []string{strs.Full(err.Error())}}
	}
	catalog := r.models.Catalog(ctx, ask.Config, viewed.Route, true)
	switch unlisted := catalog.Unlisted; {
	case len(catalog.IDs) > 0 && !catalog.StandIn:
		return status.Row{Label: "Connectivity", Value: "Connected; lists " + strs.Count(len(catalog.IDs), "model"), Mark: status.Good}
	case unlisted != nil && unlisted.Status != 0:
		return status.Row{Label: "Connectivity", Value: fmt.Sprintf("Model listing failed: HTTP %d", unlisted.Status),
			Mark: status.Bad}
	case unlisted != nil && unlisted.Err != nil:
		return status.Row{Label: "Connectivity", Value: "Unreachable", Mark: status.Bad, Notes: []string{strs.Full(unlisted.Err.Error())}}
	}
	return status.Row{Label: "Connectivity", Value: "No model list available", Mark: status.Plain}
}
