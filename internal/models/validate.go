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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verdict is the validation result for a requested model switch.
type Verdict struct {
	Accepted bool
	Message  string
	// Model is the ID to store: the provider's listed ID when the requested one matched it only by case, by a leading name of this
	// provider, or by a single vendor prefix the listing adds; otherwise the requested ID. Empty when rejected.
	Model string
}

func accept(message string) Verdict { return Verdict{Accepted: true, Message: message} }

// lookedUp accepts model under the provider's listed ID, explaining the lookup when the two differ.
func lookedUp(model, listed, why string) Verdict {
	if listed == model {
		return Verdict{Accepted: true, Model: model}
	}
	return Verdict{Accepted: true, Model: listed, Message: fmt.Sprintf("`%s` %s, so `%s` is used.", model, why, listed)}
}

func reject(message string) Verdict { return Verdict{Message: message} }

// suggestions returns a formatted line of up to three close model ID matches, or "".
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

// private reports whether host is loopback, private, or single-label (indicating a local or user-run server).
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

// spaced reports whether model IDs containing spaces are allowed on route.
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

// Validate checks whether route.Model is valid for route, rejecting invalid or non-chat models and suggesting alternatives when unlisted.
// An accepted verdict names the ID to store in Model.
func (m *Models) Validate(ctx context.Context, cfg *config.Config, route provider.Route) Verdict {
	verdict := m.validate(ctx, cfg, route)
	if verdict.Accepted && verdict.Model == "" {
		verdict.Model = strings.TrimSpace(route.Model)
	}
	return verdict
}

// validate checks route.Model against the route's listing.
func (m *Models) validate(ctx context.Context, cfg *config.Config, route provider.Route) Verdict {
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
		return reject("Model names cannot contain spaces.")
	}
	if rows, ok := m.Listing(ctx, cfg, route, false); ok {
		if row, ok := Find(rows, model); ok {
			if facts := m.merged(ctx, cfg, route, &row, false); !chats(row, facts) {
				return reject("`" + model + "` is a " + cmp.Or(facts.Kind, "media") + " model and cannot chat. Pick a chat model.")
			}
		}
	}
	catalog := m.Catalog(ctx, cfg, route, false)
	if listed, why, ok := m.lookup(cfg, route, catalog.IDs, model); ok {
		return lookedUp(model, listed, why)
	}
	elsewhere := m.elsewhere(cfg, route, model)
	switch {
	case len(catalog.IDs) == 0 && catalog.Unlisted != nil:
		return accept(fmt.Sprintf("`%s` was accepted without validation. %s", model, catalog.Unlisted.Reason(label)) + elsewhere)
	case len(catalog.IDs) == 0:
		return accept(fmt.Sprintf("%s returned no models, so `%s` was accepted without validation.", label, model) + elsewhere)
	}
	cutoff := 0.5
	if route.Mode == provider.ModeAnthropicMessages || spec.Mode == provider.ModeAnthropicMessages {
		cutoff = 0.4
	}
	similar := suggestions(model, catalog.IDs, cutoff) + elsewhere
	switch {
	case catalog.StandIn:
		return accept(fmt.Sprintf("`%s` is not in the models.dev list for %s, and %s could not be queried. It will still work if %s supports it.",
			model, label, label, label) + similar)
	case route.Mode == provider.ModeACP || spec.Mode == provider.ModeACP:
		return accept(fmt.Sprintf("`%s` is not in the models %s offers your account. If unavailable, the program may choose a different model.",
			model, label) + similar)
	case own:
		return accept(fmt.Sprintf("`%s` is not listed at %s. It will still work if the server exposes hidden models or aliases.",
			model, cmp.Or(spec.ModelsURL, route.Address.Put(strings.TrimRight(route.BaseURL, "/")+"/models"))) + similar)
	case route.Mode == provider.ModeAnthropicMessages:
		return accept(fmt.Sprintf("`%s` is not in %s's model list, so it was accepted without validation. It will still work if your account has "+
			"access or uses an alias.", model, label) + similar)
	case route.Local || spec.Local:
		return accept(fmt.Sprintf("`%s` is not in the local server's model list. It will still work if the server exposes hidden models "+
			"or aliases.", model) + similar)
	}
	return reject(fmt.Sprintf("%s does not offer model `%s`.%s", label, model, similar))
}

// lookup finds the listed ID that model names on route: an exact match, a match ignoring case, the rest of model after a leading
// "<provider>:" or "<provider>/" that names this provider, the rest of a "<vendor>/<model>" when the listing serves it bare, or the one
// listed "<vendor>/<model>" when exactly one exists. It never guesses from the shape of an ID: every answer is an ID the provider lists.
func (m *Models) lookup(cfg *config.Config, route provider.Route, ids []string, model string) (listed, why string, ok bool) {
	find := func(want string) (string, bool) {
		if slices.Contains(ids, want) {
			return want, true
		}
		at := slices.IndexFunc(ids, func(have string) bool { return strings.EqualFold(have, want) })
		if at < 0 {
			return "", false
		}
		return ids[at], true
	}
	if found, ok := find(model); ok {
		return found, "is listed with different capitals", true
	}
	if cut := strings.IndexAny(model, ":/"); cut > 0 && cut < len(model)-1 {
		if prefix, rest := strings.TrimSpace(model[:cut]), strings.TrimSpace(model[cut+1:]); m.names(cfg, route, prefix) {
			if found, ok := find(rest); ok {
				return found, "starts with the name of this provider", true
			}
		}
	}
	if vendor, bare, cut := strings.Cut(model, "/"); cut {
		// A flat listing serves the bare ID: the vendor prefix copied from a relay's naming is dropped when the rest is listed.
		if strings.TrimSpace(vendor) == "" {
			return "", "", false
		}
		if found, ok := find(strings.TrimSpace(bare)); ok {
			return found, "is listed without its vendor prefix", true
		}
		return "", "", false
	}
	unique := ""
	for _, id := range ids {
		vendor, bare, cut := strings.Cut(id, "/")
		if !cut || strings.TrimSpace(vendor) == "" || !strings.EqualFold(bare, model) {
			continue
		}
		if unique != "" && unique != id {
			return "", "", false
		}
		unique = id
	}
	if unique == "" {
		return "", "", false
	}
	return unique, "is listed only with its vendor prefix", true
}

// ListedID returns the ID route.Model names in the route's cached listing (see lookup), or route.Model when the cache holds no match.
// It never queries the provider.
func (m *Models) ListedID(ctx context.Context, cfg *config.Config, route provider.Route) string {
	model := strings.TrimSpace(route.Model)
	if model == "" {
		return ""
	}
	if listed, _, ok := m.lookup(cfg, route, m.Catalog(Offline(ctx), cfg, route, false).IDs, model); ok {
		return listed
	}
	return model
}

// names reports whether name is this route's provider ID, kind, or one of the kind's aliases.
func (m *Models) names(cfg *config.Config, route provider.Route, name string) bool {
	if name == "" {
		return false
	}
	known := []string{route.Provider, route.Spec}
	if instance, ok := m.providers.Instance(cfg, route.Provider); ok {
		known = append(append(known, instance.ID, instance.Spec.Name), instance.Spec.Aliases...)
	}
	if spec, ok := m.providers.Spec(route.Spec); ok {
		known = append(known, spec.Aliases...)
	}
	return slices.ContainsFunc(known, func(have string) bool { return have != "" && strings.EqualFold(have, name) })
}

// elsewhere suggests other configured providers listing model or matching its vendor prefix.
func (m *Models) elsewhere(cfg *config.Config, route provider.Route, model string) string {
	owners := m.Owners(cfg, route, model)
	var lines []string
	if len(owners) > 0 {
		labels, picks := make([]string, len(owners)), make([]string, len(owners))
		for i, owner := range owners {
			labels[i], picks[i] = owner.Label, pickCommand(owner.Provider, owner.Model)
		}
		lines = append(lines, fmt.Sprintf("`%s` is listed by %s. Select it with %s.", model, strs.And(labels), strs.Or(picks)))
	}
	if vendor, rest, ok := strings.Cut(model, "/"); ok && strings.TrimSpace(rest) != "" {
		instance, found := m.providers.Instance(cfg, vendor)
		listed := slices.ContainsFunc(owners, func(owner Owner) bool { return owner.Provider == instance.ID })
		if found && !instance.Disabled && !strings.EqualFold(instance.ID, route.Provider) && !listed {
			lines = append(lines, fmt.Sprintf("`%s` matches provider %s in this profile. Select it with %s.", model, instance.Label(),
				pickCommand(instance.ID, strings.TrimSpace(rest))))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n" + strings.Join(lines, " ")
}

// pickCommand formats the /model command for selecting model on provider id.
func pickCommand(id, model string) string {
	return "`/model " + strs.Quote(model) + " --provider " + strs.Quote(id) + "`"
}
