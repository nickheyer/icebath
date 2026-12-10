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

// Verdict is the validation result for a requested model switch.
type Verdict struct {
	Accepted bool
	Message  string
}

func accept(message string) Verdict { return Verdict{Accepted: true, Message: message} }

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
	if slices.ContainsFunc(catalog.IDs, func(have string) bool { return strings.EqualFold(have, model) }) {
		return accept("")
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
