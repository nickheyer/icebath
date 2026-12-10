// Package known fetches sanitized choice lists (toolsets, skills, providers, profiles) for UI form fields.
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

// words strips terminal escape sequences, control chars, bidi overrides, and Unicode TAG characters for safe display.
func words(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// label sanitizes text into a single display-safe line.
func label(text string) string {
	return strs.Line(words(text))
}

// Toolsets fetches available toolsets for profile.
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

// Skills fetches available skills for profile.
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

// Providers fetches configured providers for profile.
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

// Profiles fetches available profiles.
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
