package app

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// Raw returns the unmasked text value for a setting or profile variable,
// returning "" if unset or JSON for non-string values.
func Raw(ctx context.Context, service configv1connect.ConfigServiceClient, key, profile string) (string, error) {
	response, err := service.Value(ctx, &configv1.ValueRequest{Key: key, Profile: profile, Raw: true})
	if err != nil || !response.GetFound() {
		return "", err
	}
	var text string
	if json.Unmarshal([]byte(response.GetJson()), &text) != nil {
		return response.GetJson(), nil
	}
	return text, nil
}

// ScopeLabel returns a plain-English label for a setting or section scope, or empty when unspecified.
func ScopeLabel(scope configv1.Scope) string {
	switch scope {
	case configv1.Scope_SCOPE_PROFILE:
		return "Profile"
	case configv1.Scope_SCOPE_GLOBAL:
		return "All profiles"
	case configv1.Scope_SCOPE_CLIENT:
		return "Client"
	}
	return ""
}

// ClientLabel returns a plain-English display name for a canonical client kind.
func ClientLabel(kind string) string {
	switch kind {
	case config.ClientDesktop:
		return "Desktop"
	case config.ClientWebapp:
		return "Web app"
	case config.ClientTUI:
		return "Terminal app"
	case config.ClientMobile:
		return "Mobile"
	case config.ClientCLI:
		return "Command line"
	}
	return kind
}

// ClientLabels formats a list of canonical client kinds for display, returning empty for universal settings.
func ClientLabels(clients []string) string {
	if len(clients) == 0 {
		return ""
	}
	labels := make([]string, 0, len(clients))
	for _, client := range clients {
		if label := ClientLabel(client); label != "" {
			labels = append(labels, label)
		}
	}
	return strings.Join(labels, ", ")
}

// MetaFacts returns labeled Scope and Applies-to facts for a setting or section.
func MetaFacts(scope configv1.Scope, clients []string) []render.Fact {
	var facts []render.Fact
	if label := ScopeLabel(scope); label != "" {
		facts = append(facts, render.Fact{Label: "Scope", Value: label})
	}
	if applies := ClientLabels(clients); applies != "" {
		facts = append(facts, render.Fact{Label: "Applies to", Value: applies})
	}
	return facts
}

// rowMetaFacts returns Scope and Applies-to facts for a setting or section row.
func rowMetaFacts(r row) []render.Fact {
	switch {
	case r.setting != nil:
		return MetaFacts(r.setting.GetScope(), r.setting.GetClients())
	case r.section != nil:
		return MetaFacts(r.section.GetScope(), r.section.GetClients())
	}
	return nil
}

// here reports whether a setting or section for clients belongs on this settings screen. The screen is the one place a person edits
// the settings of the standard icebath program, so it holds what every client honors, what the terminal app honors, and what the
// command line honors.
func here(clients []string) bool {
	return len(clients) == 0 || slices.Contains(clients, config.ClientTUI) || slices.Contains(clients, config.ClientCLI)
}

// ours keeps the settings that belong on this screen, at every depth of their entry fields, and drops a section for other clients
// once no kept setting sits in it and no kept section sits under it or folds into it. A section is for other clients when it says so,
// or when it holds settings and every one of them is for other clients, as the server judges a section for a client. Dropping a
// section can leave the section above it with nothing kept under it, so sections are dropped until none more is.
func ours(sections []*configv1.Section, settings []*configv1.Setting) ([]*configv1.Section, []*configv1.Setting) {
	declares := map[string]bool{}
	for _, setting := range settings {
		declares[setting.GetSection()] = true
	}
	kept := honored(settings)
	holds := map[string]bool{}
	for _, setting := range kept {
		holds[setting.GetSection()] = true
	}
	elsewhere := func(section *configv1.Section) bool {
		key := section.GetKey()
		return !holds[key] && (!here(section.GetClients()) || declares[key])
	}
	out := slices.Clone(sections)
	for {
		used := map[string]bool{}
		for _, section := range out {
			used[section.GetParent()], used[section.GetInto()] = true, true
		}
		next := slices.DeleteFunc(slices.Clone(out), func(section *configv1.Section) bool {
			return elsewhere(section) && !used[section.GetKey()]
		})
		if len(next) == len(out) {
			return next, kept
		}
		out = next
	}
}

// honored keeps the settings that belong on this screen and does the same for the entry fields each one declares.
func honored(settings []*configv1.Setting) []*configv1.Setting {
	kept := slices.DeleteFunc(slices.Clone(settings), func(setting *configv1.Setting) bool { return !here(setting.GetClients()) })
	for _, setting := range kept {
		if entry := setting.GetEntry(); entry != nil {
			entry.Fields = honored(entry.GetFields())
		}
	}
	return kept
}
