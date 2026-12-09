package models

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Verdict is the outcome of checking the model a switch requests: whether the switch goes ahead, and the message the user gets about the
// model.
type Verdict struct {
	Accepted bool
	Message  string
}

func accept(message string) Verdict { return Verdict{Accepted: true, Message: message} }

func reject(message string) Verdict { return Verdict{Message: message} }

// suggestions returns the line that suggests close matches of a model missing from a catalog. It is empty when no id is close.
func suggestions(model string, ids []string, cutoff float64) string {
	byLower := map[string]string{}
	var pool []string
	for _, id := range ids {
		lower := strings.ToLower(id)
		if _, seen := byLower[lower]; !seen {
			pool = append(pool, lower)
		}
		byLower[lower] = id
	}
	close := diff.Close(strings.ToLower(model), pool, 3, cutoff)
	if len(close) == 0 {
		return ""
	}
	quoted := make([]string, len(close))
	for i, id := range close {
		quoted[i] = "`" + byLower[id] + "`"
	}
	return "\nSimilar models: " + strings.Join(quoted, ", ")
}

// private reports whether a host is loopback, on a private network or a single label, which means an endpoint the user runs rather than a
// vendor's.
func private(host string) bool {
	host = strings.TrimRight(strings.ToLower(host), ".")
	switch {
	case host == "":
		return false
	case host == "localhost" || strings.HasSuffix(host, ".localhost") || !strings.Contains(host, ".") && net.ParseIP(host) == nil:
		return true
	}
	for _, suffix := range []string{".local", ".lan", ".internal", ".home", ".localdomain"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified())
}

func hostOf(base string) string {
	parsed, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return ""
	}
	return parsed.Hostname()
}

// spaced reports whether a model id with spaces can be valid on the route: a local server, a provider whose address is the user's to give,
// or the user's own base URL rather than the kind's.
func spaced(route provider.Route, spec provider.Spec, own bool) bool {
	if route.Local || spec.Local || own {
		return true
	}
	host := hostOf(route.BaseURL)
	if host == "" {
		return false
	}
	stock := hostOf(spec.BaseURL)
	return private(host) || stock != "" && host != stock
}

// Validate checks the model that a switch to the route requests, without rewriting its id. It refuses an empty id, an id with spaces,
// which vendor catalogs never use, a model the provider's listing states does not answer in text, or a model missing from the provider's
// listing. It accepts the model with a note when the models.dev registry's models replace the listing, when no list could be read, or
// when the listing can omit models. For a model that is not listed, it suggests up to three close matches, and names the other providers
// of the profile that list it, or that its vendor/ part names, with the command that picks it there. It never switches the provider.
func (m *Models) Validate(ctx context.Context, cfg *config.Config, route provider.Route) Verdict {
	model := strings.TrimSpace(route.Model)
	spec := m.Spec(route)
	label, own := cmp.Or(spec.DisplayName, spec.Name, route.Provider), false
	if registered, ok := m.providers.Spec(route.Spec); ok {
		own = registered.Own()
	}
	if instance, ok := m.providers.Instance(cfg, route.Provider); ok {
		label, own = instance.Label(), instance.Own
	}
	switch {
	case model == "":
		return reject("Enter a model.")
	case strings.ContainsFunc(model, unicode.IsSpace) && !spaced(route, spec, own):
		return reject("A model name can't have spaces.")
	}
	if rows, ok := m.Listing(ctx, cfg, route, false); ok {
		if row, ok := Find(rows, model); ok {
			if facts := m.merged(ctx, cfg, route, &row, false); !chats(row, facts) {
				return reject("`" + model + "` makes " + cmp.Or(facts.Kind, "media") + " and can't chat. Pick a chat model.")
			}
		}
	}
	catalog := m.Catalog(ctx, cfg, route, false)
	if slices.ContainsFunc(catalog.IDs, func(have string) bool { return strings.EqualFold(have, model) }) {
		return accept("")
	}
	elsewhere := m.elsewhere(cfg, route, model)
	switch {
	case len(catalog.IDs) == 0 && catalog.Unlisted != nil:
		return accept(fmt.Sprintf("`%s` was accepted without a check. %s", model, catalog.Unlisted.Reason(label)) + elsewhere)
	case len(catalog.IDs) == 0:
		return accept(fmt.Sprintf("%s did not list any models, so `%s` was accepted without a check.", label, model) + elsewhere)
	}
	cutoff := 0.5
	if route.Mode == provider.ModeAnthropicMessages || spec.Mode == provider.ModeAnthropicMessages {
		cutoff = 0.4
	}
	similar := suggestions(model, catalog.IDs, cutoff) + elsewhere
	switch {
	case catalog.StandIn:
		return accept(fmt.Sprintf("`%s` is not among the %s models models.dev lists, and %s could not be asked. It still works if %s has it.",
			model, label, label, label) + similar)
	case route.Mode == provider.ModeACP || spec.Mode == provider.ModeACP:
		return accept(fmt.Sprintf("`%s` is not among the models %s offers your account. When the program does not have the model, it answers "+
			"with a model it picks.", model, label) + similar)
	case own:
		return accept(fmt.Sprintf("`%s` is not in the list of models at %s. It still works if the server has hidden models or other names for "+
			"them.", model, cmp.Or(spec.ModelsURL, route.Address.Put(strings.TrimRight(route.BaseURL, "/")+"/models"))) + similar)
	case route.Mode == provider.ModeAnthropicMessages:
		return accept(fmt.Sprintf("`%s` is not in %s's list of models, so it was accepted without a check. It still works if your account has "+
			"early access, or the provider knows the model by another name.", model, label) + similar)
	case route.Local || spec.Local:
		return accept(fmt.Sprintf("`%s` is not in the list of models on this computer's server. It still works if the server has hidden models "+
			"or other names for them.", model) + similar)
	}
	return reject(fmt.Sprintf("%s has no model `%s`.%s", label, model, similar))
}

// elsewhere returns the line that names where else in the profile a model missing from the route's catalog is: the other providers whose
// kept listing lists it, and a provider whose id is the vendor part of a vendor/model id, each with the command that picks it there. It is
// empty when there is none. Nothing is fetched and nothing switches.
func (m *Models) elsewhere(cfg *config.Config, route provider.Route, model string) string {
	owners := m.Owners(cfg, route, model)
	var lines []string
	if len(owners) > 0 {
		labels, picks := make([]string, len(owners)), make([]string, len(owners))
		for i, owner := range owners {
			labels[i], picks[i] = owner.Label, pickCommand(owner.Provider, owner.Model)
		}
		lines = append(lines, fmt.Sprintf("`%s` is listed by %s. Pick it there with %s.", model, strs.And(labels), strs.Or(picks)))
	}
	if vendor, rest, ok := strings.Cut(model, "/"); ok && strings.TrimSpace(rest) != "" {
		instance, found := m.providers.Instance(cfg, vendor)
		listed := slices.ContainsFunc(owners, func(owner Owner) bool { return owner.Provider == instance.ID })
		if found && !instance.Disabled && !strings.EqualFold(instance.ID, route.Provider) && !listed {
			lines = append(lines, fmt.Sprintf("`%s` names %s, a provider of this profile. Pick it there with %s.", model, instance.Label(),
				pickCommand(instance.ID, strings.TrimSpace(rest))))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n" + strings.Join(lines, " ")
}

// pickCommand returns the /model command that picks the model on the provider with the id, each word quoted where a session reads it as
// more than itself.
func pickCommand(id, model string) string {
	return "`/model " + strs.Quote(model) + " --provider " + strs.Quote(id) + "`"
}
