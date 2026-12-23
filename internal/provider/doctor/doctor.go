package doctor

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Warn when an OAuth sign-in expires within this window.
const ending = 3 * 24 * time.Hour

type checks struct {
	// Provider service the status messages come from, the same every client reads.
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
				Detail: "requests and model lookups skip it until /providers enable " + message.GetName() + " turns it on"})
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
			Fix: "Turn a provider on with /providers enable <provider>."})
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
			Fix: "Sign in again to account " + title + " for " + name + " in /providers."}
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
				Fix: "Set a key for account " + title + " with /providers connect " + message.GetName() + " key <key>, or sign in to it for " +
					name + " in /providers.", Key: "missing:" + key})
		}
	}
	if expires := account.GetExpires(); expires != nil && account.GetStatus() != credentials.NeedsSignIn {
		if left := time.Until(expires.AsTime()); left > 0 && left < ending && !account.GetRenewable() {
			out = append(out, doctor.Finding{Status: doctor.Note, Text: name + ": sign-in for " + title + " expires " +
				expires.AsTime().Local().Format("Mon 2 Jan 15:04"), Key: "ending:" + key,
				Fix: "Sign in again to account " + title + " for " + name + " in /providers before it expires."})
		}
	}
	return out
}

// answers verifies connectivity by requesting the provider's model list when supported, or, for a Messages-protocol route at an address
// other than its kind's own host, by sending the smallest Messages request. A key failure whose provider has a working signed-in account is
// a note, since requests fall back to that account.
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
	if c.gateway(instance, route) {
		return c.fallen(ctx, cfg, instance, viewed, c.messages(ctx, cfg, instance, route)), nil
	}
	// Skip model listing when the provider's listing endpoint rejects valid keys.
	if listingRefuses(instance, route) {
		return []doctor.Finding{{Status: doctor.Good, Text: name + " has a key",
			Detail: "model listing rejects valid keys, so connectivity check was skipped"}}, nil
	}
	catalog := c.models.Catalog(ctx, cfg, route, true)
	unlisted := catalog.Unlisted
	var finding doctor.Finding
	switch {
	case len(catalog.IDs) > 0 && !catalog.StandIn:
		return []doctor.Finding{{Status: doctor.Good, Text: name + " accepts its key", Detail: "lists " + strs.Count(len(catalog.IDs), "model")}}, nil
	case unlisted == nil:
		return nil, nil
	case unlisted.Status == http.StatusUnauthorized || unlisted.Status == http.StatusForbidden:
		finding = doctor.Finding{Status: doctor.Fail, Text: name + " rejected its key", Detail: fmt.Sprintf("HTTP %d", unlisted.Status),
			Fix: "Set a valid key for " + name + " with /providers connect " + id + " key <key>.", Key: "refused"}
	case unlisted.Status == http.StatusPaymentRequired:
		finding = doctor.Finding{Status: doctor.Fail, Text: name + " reports insufficient credit", Detail: "HTTP 402",
			Fix: "Add credit to your " + name + " account, or pick another provider with /model.", Key: "credit"}
	case unlisted.Status == http.StatusTooManyRequests:
		finding = doctor.Finding{Status: doctor.Warn, Text: name + " is rate-limiting requests", Detail: "HTTP 429",
			Fix: "Wait and retry, or switch to another account or provider.", Key: "limited"}
	case unlisted.Status != 0:
		finding = doctor.Finding{Status: doctor.Warn, Text: fmt.Sprintf("%s returned HTTP %d from model listing", name, unlisted.Status),
			Key: "status"}
	case unlisted.Err != nil:
		finding = doctor.Finding{Status: doctor.Fail, Text: name + " is unreachable", Detail: doctor.Said(unlisted.Err), Key: "unreached",
			Fix: "Check network connectivity and the " + name + " address: " + route.Shown() + "."}
	default:
		return nil, nil
	}
	return c.fallen(ctx, cfg, instance, viewed, []doctor.Finding{finding}), nil
}

// fallen turns failed findings for a route that does not sign in into notes when another account of the same provider signs in and
// answers, because requests then fall back to that account.
func (c checks) fallen(ctx context.Context, cfg *config.Config, instance provider.Instance, viewed credentials.Viewed,
	findings []doctor.Finding) []doctor.Finding {
	if viewed.Route.Auth == provider.AuthOAuth || viewed.Route.Auth == provider.AuthGCPOAuth ||
		!slices.ContainsFunc(findings, func(f doctor.Finding) bool { return f.Status == doctor.Fail || f.Status == doctor.Warn }) {
		return findings
	}
	if !c.signedInWorks(ctx, cfg, instance, viewed.Account.Name) {
		return findings
	}
	for i, f := range findings {
		if f.Status == doctor.Fail || f.Status == doctor.Warn {
			findings[i].Status, findings[i].Detail, findings[i].Fix = doctor.Note, "The signed-in account of this provider works, so requests fall back to it", ""
		}
	}
	return findings
}

// signedInWorks reports whether an account of instance other than skip signs in, rather than using a key, and answers with a model list.
func (c checks) signedInWorks(ctx context.Context, cfg *config.Config, instance provider.Instance, skip string) bool {
	for _, name := range instance.Accounts {
		if name == skip {
			continue
		}
		viewed, err := c.credentials.View(instance, "", name, nil)
		if err != nil || viewed.Account.Name != name || viewed.Route.Auth != provider.AuthOAuth && viewed.Route.Auth != provider.AuthGCPOAuth {
			continue
		}
		if catalog := c.models.Catalog(ctx, cfg, viewed.Route, true); len(catalog.IDs) > 0 && !catalog.StandIn {
			return true
		}
	}
	return false
}

// gateway reports whether route speaks the Messages protocol at an address other than its kind's own host (a proxy or a cloud route),
// where a model list is often missing even though requests work and the kind's own host would refuse the gateway's key.
func (c checks) gateway(instance provider.Instance, route provider.Route) bool {
	if route.Mode != provider.ModeAnthropicMessages || route.Sign != nil {
		return false
	}
	registered, ok := c.providers.Spec(instance.Spec.Name)
	own := ""
	if ok {
		own = httpx.BaseHost(registered.BaseURL)
	}
	host := httpx.BaseHost(route.BaseURL)
	return host != "" && host != own
}

// messagesProbe is the smallest Messages request: one user message and a single output token.
type messagesProbe struct {
	Model     string           `json:"model"`
	MaxTokens int              `json:"max_tokens"`
	Messages  []messagesPrompt `json:"messages"`
}

type messagesPrompt struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// messages posts the smallest Messages request to route's address with the route's own key header, extra headers and api-version query,
// and judges whether the route and its key work. It needs the configured model: no model name is ever assumed.
func (c checks) messages(ctx context.Context, cfg *config.Config, instance provider.Instance, route provider.Route) []doctor.Finding {
	name, host := instance.Label(), httpx.BaseHost(route.BaseURL)
	model := strings.TrimSpace(route.Model)
	if model == "" {
		return []doctor.Finding{{Status: doctor.Note, Text: name + " at " + host + " was not checked because no model is set for it",
			Key: "gateway-model", Fix: "Pick a model for " + name + " with /model so the route can be checked."}}
	}
	key, err := route.Key(ctx)
	if err != nil || key == "" {
		return []doctor.Finding{{Status: doctor.Fail, Text: name + " has no key configured for " + host, Detail: doctor.Said(err),
			Key: "gateway-key", Fix: "Set a key for " + name + " with /providers connect " + instance.ID + " key <key>."}}
	}
	header := http.Header{}
	for field, value := range route.KeyForm().Headers(key) {
		header.Set(field, value)
	}
	for field, value := range route.Headers {
		header.Set(field, value)
	}
	header.Set("Content-Type", "application/json")
	if header.Get("anthropic-version") == "" {
		header.Set("anthropic-version", provider.AnthropicVersion)
	}
	address := strings.TrimSuffix(strings.TrimRight(route.BaseURL, "/"), "/v1") + "/v1/messages"
	if version := instance.Spec.MessagesAPIVersion; version != "" && !strings.Contains(route.BaseURL, "api-version") {
		address += "?api-version=" + url.QueryEscape(version)
	}
	body, _ := json.Marshal(messagesProbe{Model: model, MaxTokens: 1, Messages: []messagesPrompt{{Role: "user", Content: "ping"}}})
	status, answer, err := doctor.Probe(ctx, cfg, http.MethodPost, address, header, body)
	switch {
	case err != nil:
		return []doctor.Finding{{Status: doctor.Warn, Text: "Could not verify " + host + " for " + name, Detail: doctor.Said(err), Key: "gateway",
			Fix: "Check network connectivity and the " + name + " address: " + route.Shown() + "."}}
	case status == http.StatusOK || status == http.StatusBadRequest && protocolRefusal(answer):
		return []doctor.Finding{{Status: doctor.Good, Text: name + " accepts its key at " + host, Detail: fmt.Sprintf("HTTP %d from a Messages request", status)}}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return []doctor.Finding{{Status: doctor.Fail, Text: host + " rejected the key for " + name, Detail: fmt.Sprintf("HTTP %d", status),
			Key: "gateway-refused", Fix: "Set a valid key for " + name + " with /providers connect " + instance.ID + " key <key>."}}
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Could not verify " + host + " for " + name, Detail: fmt.Sprintf("HTTP %d", status),
		Key: "gateway"}}
}

// protocolRefusal reports whether body is the Messages protocol's own error object ({"type": "error", "error": {...}}), which proves the
// request reached the API with a working key; a proxy's HTML error page is not.
func protocolRefusal(body []byte) bool {
	var answer struct {
		Type  string         `json:"type"`
		Error map[string]any `json:"error"`
	}
	return json.Unmarshal(body, &answer) == nil && answer.Type == "error" && answer.Error != nil
}

// listingRefuses reports whether the route has a credential for a kind with a model listing endpoint that rejects valid keys.
func listingRefuses(instance provider.Instance, route provider.Route) bool {
	keyed := strings.TrimSpace(route.APIKey) != "" || route.Token != nil || route.Sign != nil
	return instance.Spec.ListingRefusesKey && keyed
}
