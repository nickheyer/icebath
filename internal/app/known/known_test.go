package known

import (
	"context"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	skillsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// hostile is what a service could say about an item: a color and a window title escape sequence, a carriage return, a bidirectional
// override and a hidden Unicode TAG character. named is how a card shows it as a name, and told how it shows as a meaning
const (
	hostile = "Plan\x1b[31m\x1b]0;x\x07 the\rrelease\u202e\U000E0041"
	named   = "Plan the release"
	told    = "Plan the\nrelease"
)

// Each service answers its list with items whose names, titles and descriptions are hostile
type toolsListing struct {
	toolsv1connect.UnimplementedToolServiceHandler
}

func (toolsListing) List(context.Context, *toolsv1.ListRequest) (*toolsv1.ListResponse, error) {
	return &toolsv1.ListResponse{Sets: []*toolsv1.Set{{Name: hostile, Title: hostile, About: hostile}, {Name: "bare" + hostile}}}, nil
}

type skillsListing struct {
	skillsv1connect.UnimplementedSkillsServiceHandler
}

func (skillsListing) List(context.Context, *skillsv1.ListRequest) (*skillsv1.ListResponse, error) {
	return &skillsv1.ListResponse{Skills: []*skillsv1.Skill{{Name: hostile, Description: hostile}}}, nil
}

type providersListing struct {
	providerv1connect.UnimplementedProviderServiceHandler
}

func (providersListing) List(context.Context, *providerv1.ListRequest) (*providerv1.ListResponse, error) {
	return &providerv1.ListResponse{Providers: []*providerv1.Provider{{Name: hostile, DisplayName: hostile}, {Name: "bare" + hostile}}}, nil
}

type profilesListing struct {
	profilev1connect.UnimplementedProfileServiceHandler
}

func (profilesListing) List(context.Context, *profilev1.ListRequest) (*profilev1.ListResponse, error) {
	return &profilev1.ListResponse{Profiles: []*profilev1.Profile{{Name: hostile}}}, nil
}

// Every set a form's list field picks from reaches the cards with names and meanings that are safe to draw, a name on one line, while
// each value stays what the service gave, since the form sends it back
func TestChoicesAreSafeToDrawAndKeepTheirValues(t *testing.T) {
	services := connect.NewServer()
	toolsv1connect.RegisterToolServiceHandler(services, toolsListing{})
	skillsv1connect.RegisterSkillsServiceHandler(services, skillsListing{})
	providerv1connect.RegisterProviderServiceHandler(services, providersListing{})
	profilev1connect.RegisterProfileServiceHandler(services, profilesListing{})
	conn := connect.NewClient(connectinprocess.New(services))
	ctx := t.Context()
	for set, c := range map[string]struct {
		got, want []cards.Choice
	}{
		"toolsets": {Toolsets(ctx, toolsv1connect.NewToolServiceClient(conn), "default"),
			[]cards.Choice{{Value: hostile, Label: named, Meaning: told}, {Value: "bare" + hostile, Label: "bare" + named}}},
		"skills": {Skills(ctx, skillsv1connect.NewSkillsServiceClient(conn), "default"),
			[]cards.Choice{{Value: hostile, Label: named, Meaning: told}}},
		"providers": {Providers(ctx, providerv1connect.NewProviderServiceClient(conn), "default"),
			[]cards.Choice{{Value: hostile, Label: named}, {Value: "bare" + hostile, Label: "bare" + named}}},
		"profiles": {Profiles(ctx, profilev1connect.NewProfileServiceClient(conn)), []cards.Choice{{Value: hostile, Label: named}}},
	} {
		if len(c.got) != len(c.want) {
			t.Errorf("%s: read %d choices, want %d", set, len(c.got), len(c.want))
			continue
		}
		for i, got := range c.got {
			if got != c.want[i] {
				t.Errorf("%s: choice %d is %+q, want %+q", set, i, got, c.want[i])
			}
			if strings.ContainsFunc(got.Label+got.Meaning, func(r rune) bool {
				return r == 0x1b || r == '\r' || r == 0x07 || r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r >= 0xe0000 && r <= 0xe007f
			}) {
				t.Errorf("%s: choice %d draws %+q", set, i, got)
			}
		}
	}
}
