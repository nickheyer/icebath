package doctor

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How soon before a sign-in ends the doctor says so
const ending = 3 * 24 * time.Hour

type checks struct {
	// The service of the providers, whose words for how each stands every screen and command uses
	service     providerv1connect.ProviderServiceHandler
	providers   *provider.Provider
	credentials *credentials.Credentials
	models      *models.Models
}

// Registers the checks of the providers of the profile: how each stands and whether each answers with its key
func Register(host *doctor.Doctor, service providerv1connect.ProviderServiceHandler, p *provider.Provider, c *credentials.Credentials,
	m *models.Models) {
	host.Register(checks{service: service, providers: p, credentials: c, models: m})
}

// The checks of how the providers stand, of the headers they add and of what the main model costs at each speed, and one check for each
// provider of whether it answers with its key, which says nothing of a provider whose models nothing lists
func (c checks) Checks(cfg *config.Config) []doctor.Check {
	out := []doctor.Check{{Name: "provider.providers", Title: "Providers", Area: doctor.AreaModels, Order: 10, Run: c.standing},
		{Name: "provider.headers", Title: "Headers providers add", Area: doctor.AreaModels, Order: 12, Run: c.headers},
		{Name: "provider.speeds", Title: "Speed prices", Area: doctor.AreaModels, Order: 13, Run: c.speeds}}
	for _, instance := range c.providers.Instances(cfg) {
		if !instance.Known || instance.Spec.Local {
			continue
		}
		id := instance.ID
		out = append(out, doctor.Check{Name: "provider.answers." + id, Title: instance.Label() + " answers", Area: doctor.AreaModels,
			Order: 11, Reach: doctor.Online, Run: func(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
				return c.answers(ctx, cfg, id)
			}})
	}
	return out
}

// What each provider of the profile adds to its requests, its kind's variables such as ANTHROPIC_CUSTOM_HEADERS and its own Headers and
// Query: one that can't be sent, which stops its requests, one left out because icebath sets it, and a variable of OpenAI's own host its
// address is not
func (c checks) headers(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, instance := range c.providers.Instances(cfg) {
		viewed, err := c.credentials.View(instance, "", "", nil)
		route := viewed.Route
		keyed := err == nil && (strings.TrimSpace(route.APIKey) != "" || route.Sign != nil)
		base := route.BaseURL
		if base == "" {
			base = instance.Spec.BaseURL
		}
		additions, failed := instance.Spec.Additional(instance.Settings, base, keyed, err == nil && route.Sign != nil)
		if failed != nil {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: instance.Label() + " can't send requests because one of its extra headers or parameters is invalid",
				Detail: doctor.Said(failed), Key: instance.ID + ":unsendable", Fix: "Correct what the detail names, in /providers or in the variable."})
			continue
		}
		for _, why := range additions.Refused {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: instance.Label() + " leaves out a header it is given", Detail: why,
				Key: instance.ID + ":" + why, Fix: "Remove it where the detail says it comes from, or leave it to icebath."})
		}
		for _, why := range additions.Unsent {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: instance.Label() + " does not send a variable meant for another host",
				Detail: why, Key: instance.ID + ":" + why})
		}
	}
	return out, nil
}

// speeds checks whether the main model's cost is known at each speed tier that a source lists for it beside the normal one, as a request
// the tier served is billed: a tier whose price for the model is not known leaves the cost of the requests it serves out of every sum. A
// tier the provider refused for the model is left out.
func (c checks) speeds(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	providerKey, modelKey, ok := c.providers.Primary()
	if !ok {
		return nil, nil
	}
	instance, ok := c.providers.Instance(cfg, strings.TrimSpace(cfg.GetString(providerKey)))
	if !ok || instance.Disabled {
		return nil, nil
	}
	model := cmp.Or(strings.TrimSpace(cfg.GetString(modelKey)), c.models.DefaultModel(cfg, instance))
	if model == "" {
		return nil, nil
	}
	spec := instance.Spec
	route := provider.Route{Provider: instance.ID, Spec: spec.Name, Model: model, BaseURL: spec.BaseURL, Address: instance.Address, Mode: spec.Mode,
		Auth: spec.Auth, KeyHeader: spec.KeyHeader, Local: spec.Local, Resolved: &spec}
	facts := c.models.Facts(ctx, cfg, route)
	var out []doctor.Finding
	var priced []string
	for _, tier := range facts.Tiers() {
		if facts.TierRefused(spec.Mode, tier) {
			continue
		}
		word := provider.TierWord(tier)
		if _, known := c.models.TierPrice(cfg, route, tier); !known {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "What " + model + " costs at " + word + " speed on " + instance.Label() +
				" is not known, so the requests it serves at that speed are left out of what was spent", Key: "unpriced:" + tier,
				Fix: "Pick a model whose prices are known at that speed with /model, or set Speed to Normal."})
			continue
		}
		priced = append(priced, word)
	}
	if len(out) == 0 && len(priced) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "What " + model + " costs at " + strs.And(priced) + " speed is known"})
	}
	return out, nil
}

// How each provider of the profile stands, by the words every screen uses: one turned off, one that can't take requests and why, an
// account that must sign in again, which is renewed on repair when it can be, and a sign-in that ends soon. A provider turned off is
// listed as off and nothing of it is checked further
func (c checks) standing(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	listed, err := c.service.List(ctx, &providerv1.ListRequest{Profile: cfg.Profile()})
	if err != nil {
		return nil, err
	}
	if len(listed.GetProviders()) == 0 {
		return []doctor.Finding{{Status: doctor.Fail, Text: "No provider is set up, so no model can answer", Key: "none",
			Fix: "Add a provider in /providers, or put a provider API key in the profile's .env."}}, nil
	}
	var out []doctor.Finding
	ready, off := 0, 0
	for _, message := range listed.GetProviders() {
		name := message.GetDisplayName()
		if message.GetDisabled() {
			off++
			out = append(out, doctor.Finding{Status: doctor.Note, Text: name + " is turned off", Key: "off:" + message.GetName(),
				Detail: "no request goes to it and nothing asks it for models until it is turned on in /providers"})
			continue
		}
		switch state := message.GetState(); {
		case message.GetReady():
			ready++
		case strings.HasPrefix(state, "Limit reached"):
			out = append(out, doctor.Finding{Status: doctor.Note, Text: name + ": " + strs.Lower(state), Key: "limited:" + message.GetName()})
		default:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: name + " can't take requests", Detail: state,
				Fix: strs.Full(strs.Filled(message.GetWhy(), message.GetStanding(), "Connect it in /providers.")), Key: "unready:" + message.GetName()})
		}
		for _, account := range message.GetAccounts() {
			out = append(out, c.account(cfg, message, account)...)
		}
	}
	switch {
	case ready > 0:
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(ready, "provider", "is", "are") + " ready"})
	case off == len(listed.GetProviders()):
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Every provider is turned off, so no model can answer", Key: "all-off",
			Fix: "Turn a provider on in /providers."})
	}
	return out, nil
}

// account reports a provider account's problems: it must sign in again, or its sign-in ends soon.
func (c checks) account(cfg *config.Config, message *providerv1.Provider, account *providerv1.Account) []doctor.Finding {
	name, title := message.GetDisplayName(), account.GetTitle()
	key := message.GetName() + "/" + account.GetName()
	var out []doctor.Finding
	switch account.GetStatus() {
	case credentials.NeedsSignIn, credentials.Gone:
		finding := doctor.Finding{Status: doctor.Warn, Text: name + ": the account " + title + " must sign in again",
			Detail: strs.Filled(account.GetReason(), account.GetState()), Key: "sign-in:" + key,
			Fix: "Sign " + title + " in again on the " + name + " page in /providers."}
		if account.GetRenewable() {
			finding.Repair = func(ctx context.Context) (string, error) {
				renewed, err := c.service.Renew(ctx, &providerv1.RenewRequest{Provider: message.GetName(), Account: account.GetName(),
					Profile: cfg.Profile()})
				if err != nil {
					return "", err
				}
				return "Renewed the sign-in for " + title + " on " + name + ": " + strs.Lower(renewed.GetAccount().GetState()), nil
			}
		}
		out = append(out, finding)
	case credentials.Unavailable:
		if missing := account.GetMissing(); missing != "" {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: name + ": the account " + title + " has no credential", Detail: missing,
				Fix: "Give " + title + " its key, or sign it in, on the " + name + " page in /providers.", Key: "missing:" + key})
		}
	}
	if expires := account.GetExpires(); expires != nil && account.GetStatus() != credentials.NeedsSignIn {
		if left := time.Until(expires.AsTime()); left > 0 && left < ending && !account.GetRenewable() {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: name + ": the sign-in for " + title + " ends " +
				expires.AsTime().Local().Format("Mon 2 Jan 15:04"), Key: "ending:" + key,
				Fix: "Sign " + title + " in again on the " + name + " page in /providers before then."})
		}
	}
	return out
}

// Whether the provider answers with its key, as a listing of its models asked now finds: refused, out of credit, held back, unreachable,
// or answering with its list. A kind whose listing refuses even a working key has a key when it holds one, and its listing is not asked. A
// provider turned off is never asked
func (c checks) answers(ctx context.Context, cfg *config.Config, id string) ([]doctor.Finding, error) {
	instance, ok := c.providers.Instance(cfg, id)
	if !ok || instance.Disabled {
		return nil, nil
	}
	viewed, err := c.credentials.View(instance, "", "", nil)
	if err != nil {
		return nil, nil
	}
	route, name := viewed.Route, instance.Label()
	// A kind whose listing refuses even a working key is never asked, since its listing says nothing of the key
	if listingRefuses(instance, route) {
		return []doctor.Finding{{Status: doctor.Good, Text: name + " has a key",
			Detail: "its listing of models refuses even a working key, so it is not asked"}}, nil
	}
	catalog := c.models.Catalog(ctx, cfg, route, true)
	unlisted := catalog.Unlisted
	switch {
	case len(catalog.IDs) > 0 && !catalog.StandIn:
		return []doctor.Finding{{Status: doctor.Good, Text: name + " answers with its key", Detail: "it lists " + strs.Count(len(catalog.IDs), "model")}}, nil
	case unlisted == nil:
		return nil, nil
	case unlisted.Status == http.StatusUnauthorized || unlisted.Status == http.StatusForbidden:
		return []doctor.Finding{{Status: doctor.Fail, Text: name + " refuses its key", Detail: fmt.Sprintf("HTTP %d", unlisted.Status),
			Fix: "Put a working key on the " + name + " page in /providers.", Key: "refused"}}, nil
	case unlisted.Status == http.StatusPaymentRequired:
		return []doctor.Finding{{Status: doctor.Fail, Text: name + " says the account is out of credit", Detail: "HTTP 402",
			Fix: "Add credit to your " + name + " account, or choose another provider with /model.", Key: "credit"}}, nil
	case unlisted.Status == http.StatusTooManyRequests:
		return []doctor.Finding{{Status: doctor.Warn, Text: name + " holds back requests at the moment", Detail: "HTTP 429",
			Fix: "Wait a while, or use another account or provider.", Key: "limited"}}, nil
	case unlisted.Status != 0:
		return []doctor.Finding{{Status: doctor.Warn, Text: fmt.Sprintf("%s answered the listing of its models with HTTP %d", name, unlisted.Status),
			Key: "status"}}, nil
	case unlisted.Err != nil:
		return []doctor.Finding{{Status: doctor.Fail, Text: name + " can't be reached", Detail: doctor.Said(unlisted.Err), Key: "unreached",
			Fix: "Check this computer's network and the " + name + " address: " + route.Shown() + "."}}, nil
	}
	return nil, nil
}

// Whether a route holds a key for a kind whose listing refuses even a working key, so a listing asked of it says nothing of the key
func listingRefuses(instance provider.Instance, route provider.Route) bool {
	keyed := strings.TrimSpace(route.APIKey) != "" || route.Token != nil || route.Sign != nil
	return instance.Spec.ListingRefusesKey && keyed
}
