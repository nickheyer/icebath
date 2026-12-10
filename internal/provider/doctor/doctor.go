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

// Warn when an OAuth sign-in expires within this window.
const ending = 3 * 24 * time.Hour

type checks struct {
	// Shared provider service used for status messages across UI and CLI.
	service     providerv1connect.ProviderServiceHandler
	providers   *provider.Provider
	credentials *credentials.Credentials
	models      *models.Models
}

// Register adds provider status, header, pricing, and connectivity checks to doctor.
func Register(host *doctor.Doctor, service providerv1connect.ProviderServiceHandler, p *provider.Provider, c *credentials.Credentials,
	m *models.Models) {
	host.Register(checks{service: service, providers: p, credentials: c, models: m})
}

// Checks returns provider status, header, speed-tier pricing, and per-provider connectivity checks.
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

// headers checks custom headers and query parameters for invalid, ignored, or host-mismatched entries.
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
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: instance.Label() + " cannot send requests due to an invalid extra header or parameter",
				Detail: doctor.Said(failed), Key: instance.ID + ":unsendable", Fix: "Fix the invalid entry shown in detail under /providers or in the environment variable."})
			continue
		}
		for _, why := range additions.Refused {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: instance.Label() + " ignores a configured header", Detail: why,
				Key: instance.ID + ":" + why, Fix: "Remove it from the source shown in detail, or let icebath manage it."})
		}
		for _, why := range additions.Unsent {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: instance.Label() + " skips an environment variable meant for another host",
				Detail: why, Key: instance.ID + ":" + why})
		}
	}
	return out, nil
}

// speeds checks whether pricing is known for each speed tier offered by the primary model.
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
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "Pricing for " + model + " at " + word + " speed on " + instance.Label() +
				" is unknown; requests at that speed are excluded from cost totals", Key: "unpriced:" + tier,
				Fix: "Pick a model with known pricing at that speed using /model, or set Speed to Normal."})
			continue
		}
		priced = append(priced, word)
	}
	if len(out) == 0 && len(priced) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Pricing for " + model + " at " + strs.And(priced) + " speed is known"})
	}
	return out, nil
}

// standing reports provider readiness, disabled providers, account authentication failures, and expiring sign-ins.
func (c checks) standing(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	listed, err := c.service.List(ctx, &providerv1.ListRequest{Profile: cfg.Profile()})
	if err != nil {
		return nil, err
	}
	if len(listed.GetProviders()) == 0 {
		return []doctor.Finding{{Status: doctor.Fail, Text: "No provider is configured, so no model can respond", Key: "none",
			Fix: "Add a provider in /providers, or set a provider API key in the profile's .env."}}, nil
	}
	var out []doctor.Finding
	ready, off := 0, 0
	for _, message := range listed.GetProviders() {
		name := message.GetDisplayName()
		if message.GetDisabled() {
			off++
			out = append(out, doctor.Finding{Status: doctor.Note, Text: name + " is disabled", Key: "off:" + message.GetName(),
				Detail: "requests and model lookups skip it until enabled in /providers"})
			continue
		}
		switch state := message.GetState(); {
		case message.GetReady():
			ready++
		case strings.HasPrefix(state, "Limit reached"):
			out = append(out, doctor.Finding{Status: doctor.Note, Text: name + ": " + strs.Lower(state), Key: "limited:" + message.GetName()})
		default:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: name + " cannot accept requests", Detail: state,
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
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "All providers are disabled, so no model can respond", Key: "all-off",
			Fix: "Enable a provider in /providers."})
	}
	return out, nil
}

// account reports authentication and expiration issues for a provider account.
func (c checks) account(cfg *config.Config, message *providerv1.Provider, account *providerv1.Account) []doctor.Finding {
	name, title := message.GetDisplayName(), account.GetTitle()
	key := message.GetName() + "/" + account.GetName()
	var out []doctor.Finding
	switch account.GetStatus() {
	case credentials.NeedsSignIn, credentials.Gone:
		finding := doctor.Finding{Status: doctor.Warn, Text: name + ": account " + title + " must sign in again",
			Detail: strs.Filled(account.GetReason(), account.GetState()), Key: "sign-in:" + key,
			Fix: "Re-authenticate " + title + " on the " + name + " page in /providers."}
		if account.GetRenewable() {
			finding.Repair = func(ctx context.Context) (string, error) {
				renewed, err := c.service.Renew(ctx, &providerv1.RenewRequest{Provider: message.GetName(), Account: account.GetName(),
					Profile: cfg.Profile()})
				if err != nil {
					return "", err
				}
				return "Refreshed sign-in for " + title + " on " + name + ": " + strs.Lower(renewed.GetAccount().GetState()), nil
			}
		}
		out = append(out, finding)
	case credentials.Unavailable:
		if missing := account.GetMissing(); missing != "" {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: name + ": account " + title + " has no credential", Detail: missing,
				Fix: "Set a key or sign in for " + title + " on the " + name + " page in /providers.", Key: "missing:" + key})
		}
	}
	if expires := account.GetExpires(); expires != nil && account.GetStatus() != credentials.NeedsSignIn {
		if left := time.Until(expires.AsTime()); left > 0 && left < ending && !account.GetRenewable() {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: name + ": sign-in for " + title + " expires " +
				expires.AsTime().Local().Format("Mon 2 Jan 15:04"), Key: "ending:" + key,
				Fix: "Re-authenticate " + title + " on the " + name + " page in /providers before expiration."})
		}
	}
	return out
}

// answers verifies connectivity by requesting the provider's model list when supported.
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
	// Skip model listing when the provider's listing endpoint rejects valid keys.
	if listingRefuses(instance, route) {
		return []doctor.Finding{{Status: doctor.Good, Text: name + " has a key",
			Detail: "model listing rejects valid keys, so connectivity check was skipped"}}, nil
	}
	catalog := c.models.Catalog(ctx, cfg, route, true)
	unlisted := catalog.Unlisted
	switch {
	case len(catalog.IDs) > 0 && !catalog.StandIn:
		return []doctor.Finding{{Status: doctor.Good, Text: name + " accepts its key", Detail: "lists " + strs.Count(len(catalog.IDs), "model")}}, nil
	case unlisted == nil:
		return nil, nil
	case unlisted.Status == http.StatusUnauthorized || unlisted.Status == http.StatusForbidden:
		return []doctor.Finding{{Status: doctor.Fail, Text: name + " rejected its key", Detail: fmt.Sprintf("HTTP %d", unlisted.Status),
			Fix: "Configure a valid key on the " + name + " page in /providers.", Key: "refused"}}, nil
	case unlisted.Status == http.StatusPaymentRequired:
		return []doctor.Finding{{Status: doctor.Fail, Text: name + " reports insufficient credit", Detail: "HTTP 402",
			Fix: "Add credit to your " + name + " account, or pick another provider with /model.", Key: "credit"}}, nil
	case unlisted.Status == http.StatusTooManyRequests:
		return []doctor.Finding{{Status: doctor.Warn, Text: name + " is rate-limiting requests", Detail: "HTTP 429",
			Fix: "Wait and retry, or switch to another account or provider.", Key: "limited"}}, nil
	case unlisted.Status != 0:
		return []doctor.Finding{{Status: doctor.Warn, Text: fmt.Sprintf("%s returned HTTP %d from model listing", name, unlisted.Status),
			Key: "status"}}, nil
	case unlisted.Err != nil:
		return []doctor.Finding{{Status: doctor.Fail, Text: name + " is unreachable", Detail: doctor.Said(unlisted.Err), Key: "unreached",
			Fix: "Check network connectivity and the " + name + " address: " + route.Shown() + "."}}, nil
	}
	return nil, nil
}

// listingRefuses reports whether the route has a credential for a kind with a model listing endpoint that rejects valid keys.
func listingRefuses(instance provider.Instance, route provider.Route) bool {
	keyed := strings.TrimSpace(route.APIKey) != "" || route.Token != nil || route.Sign != nil
	return instance.Spec.ListingRefusesKey && keyed
}
