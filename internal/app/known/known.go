// Package known reads the sets a form's list field picks items from.
// Those are an installation's toolsets, skills, providers and profiles.
// A set that can't be read gives an empty list, and the field takes typed items.
package known

import (
	"cmp"
	"context"

	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// words returns what a service said about an item, safe for any card to draw: without escape sequences, control characters,
// bidirectional controls and Unicode TAG characters. An item's value is never changed, since it is what the form sends back.
func words(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// label returns a name a service gave an item as one line that is safe to draw.
func label(text string) string {
	return strs.Line(words(text))
}

// Toolsets returns the profile's toolsets by name, with their titles and what they are.
// It reads them off the UI loop.
func Toolsets(ctx context.Context, service toolsv1connect.ToolServiceClient, profile string) []cards.Choice {
	listed, err := service.List(ctx, &toolsv1.ListRequest{Profile: profile})
	if err != nil {
		return nil
	}
	var choices []cards.Choice
	for _, set := range listed.GetSets() {
		choices = append(choices, cards.Choice{Value: set.GetName(), Label: label(cmp.Or(set.GetTitle(), set.GetName())), Meaning: words(set.GetAbout())})
	}
	return choices
}

// Skills returns the profile's skills by the names the agent loads them by.
// Each has what it does.
// It reads them off the UI loop.
func Skills(ctx context.Context, service skillsv1connect.SkillsServiceClient, profile string) []cards.Choice {
	listed, err := service.List(ctx, &skillsv1.ListRequest{Scope: &skillsv1.Scope{Profile: profile}})
	if err != nil {
		return nil
	}
	var choices []cards.Choice
	for _, skill := range listed.GetSkills() {
		choices = append(choices, cards.Choice{Value: skill.GetName(), Label: label(skill.GetName()), Meaning: words(skill.GetDescription())})
	}
	return choices
}

// Providers returns the profile's providers by name, shown by their display names.
// It reads them off the UI loop.
func Providers(ctx context.Context, service providerv1connect.ProviderServiceClient, profile string) []cards.Choice {
	listed, err := service.List(ctx, &providerv1.ListRequest{Profile: profile})
	if err != nil {
		return nil
	}
	var choices []cards.Choice
	for _, entry := range listed.GetProviders() {
		choices = append(choices, cards.Choice{Value: entry.GetName(), Label: label(cmp.Or(entry.GetDisplayName(), entry.GetName()))})
	}
	return choices
}

// Profiles returns this installation's profiles by name.
// It reads them off the UI loop.
func Profiles(ctx context.Context, service profilev1connect.ProfileServiceClient) []cards.Choice {
	listed, err := service.List(ctx, &profilev1.ListRequest{})
	if err != nil {
		return nil
	}
	var choices []cards.Choice
	for _, profile := range listed.GetProfiles() {
		choices = append(choices, cards.Choice{Value: profile.GetName(), Label: label(profile.GetName())})
	}
	return choices
}
