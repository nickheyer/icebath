package server

import (
	"context"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/extensions/places"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

func (s *service) Projects(ctx context.Context, request *extensionsv1.ProjectsRequest) (*extensionsv1.ProjectsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.projects(ctx, cfg, strings.TrimSpace(request.GetFolder())), nil
}

// The extensions of the project the folder is in as the app shows them, and what the person said of those of the profile's other
// projects
func (s *service) projects(ctx context.Context, cfg *config.Config, folder string) *extensionsv1.ProjectsResponse {
	out := &extensionsv1.ProjectsResponse{On: extensions.ProjectsOn(cfg)}
	seen := map[string]bool{}
	if folder != "" {
		out.Root = places.Root(folder)
		locals, refused := s.host.Locals(cfg, folder)
		for _, l := range locals {
			out.Extensions = append(out.Extensions, s.projectExtension(ctx, cfg, l))
			seen[l.Found.Dir] = true
		}
		for _, r := range refused {
			out.Refused = append(out.Refused, &extensionsv1.ProjectRefused{Dir: r.Dir, Why: r.Why})
		}
	}
	running := map[string]bool{}
	for _, guest := range s.host.Placed(cfg.Profile()) {
		running[guest.Extension().Dir] = true
	}
	for _, a := range s.host.Agreements(cfg) {
		if seen[a.Dir] {
			continue
		}
		state, why := extensions.PlaceOn, "You allowed it."
		if !a.On {
			state, why = extensions.PlaceOff, "You turned it off."
		}
		out.Agreed = append(out.Agreed, &extensionsv1.ProjectExtension{Name: a.Name, Title: a.Name, Dir: a.Dir, Root: a.Root, State: state,
			Why: why, Running: running[a.Dir]})
	}
	return out
}

// An extension of a project as the app shows it, with what a person reads before they allow it
func (s *service) projectExtension(ctx context.Context, cfg *config.Config, l *extensions.Local) *extensionsv1.ProjectExtension {
	e := l.Extension
	out := &extensionsv1.ProjectExtension{Name: e.Name, Title: e.Title(), Dir: l.Found.Dir, Root: e.Place, State: l.State, Why: l.Why,
		Replaces: l.Replaces, Review: s.host.PlaceReview(ctx, cfg, l)}
	if m := e.Manifest; m != nil {
		out.Version, out.Description = m.Version, m.Description
	}
	out.Running = slices.ContainsFunc(s.host.Placed(cfg.Profile()), func(g *extensions.Guest) bool { return g.Extension().Dir == l.Found.Dir })
	for _, setting := range s.host.PlaceSettings(l) {
		out.Settings = append(out.Settings, &extensionsv1.ProjectSetting{Key: setting.Key, Title: setting.Title, About: setting.About,
			Value: setting.Value, Typed: setting.Typed, Kept: setting.Kept})
	}
	return out
}

func (s *service) AllowProject(ctx context.Context, request *extensionsv1.ProjectExtensionRequest) (*extensionsv1.ProjectExtensionResponse,
	error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &extensionsv1.ProjectExtensionResponse{}, failed(s.host.AllowPlace(cfg, request.GetFolder(), request.GetDir(), request.GetOn()))
}

func (s *service) TurnProject(ctx context.Context, request *extensionsv1.TurnProjectRequest) (*extensionsv1.ProjectExtensionResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &extensionsv1.ProjectExtensionResponse{}, failed(s.host.TurnPlace(cfg, request.GetDir(), request.GetOn()))
}

func (s *service) ForgetProject(ctx context.Context, request *extensionsv1.ProjectExtensionRequest) (*extensionsv1.ProjectExtensionResponse,
	error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &extensionsv1.ProjectExtensionResponse{}, failed(s.host.ForgetPlace(cfg, request.GetDir()))
}

func (s *service) SetProjectSetting(ctx context.Context, request *extensionsv1.SetProjectSettingRequest) (
	*extensionsv1.ProjectExtensionResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	l, err := s.host.LocalAt(cfg, request.GetFolder(), request.GetDir())
	if err != nil {
		return nil, failed(err)
	}
	value, err := s.host.ReadPlaceSetting(l.Extension, request.GetKey(), request.GetValue())
	if err != nil {
		return nil, failed(err)
	}
	return &extensionsv1.ProjectExtensionResponse{}, failed(s.host.SetPlaceSetting(cfg, l.Extension, request.GetKey(), value))
}

// The words of /extensions project: the extensions of the project the session works in and how each stands, and show, allow, on, off and
// forget of one by its name, and set of one of its settings
func (v *Verbs) project(ctx context.Context, cfg *config.Config, folder, line string, words []strs.Word) (string, error) {
	verb := "list"
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
		words = words[1:]
	}
	given, err := slash.Parse("extensions", "project "+verb, Usage, slash.Options{}, line, words)
	if err != nil {
		return "", err
	}
	host := v.service.host
	if !extensions.ProjectsOn(cfg) {
		return "This profile loads no extensions of projects. Turn on Project extensions in the settings of /extensions to have them.", nil
	}
	if folder == "" {
		return "", given.Wrong("This place works in no folder, so it has no project. Type it in a session that works in one.")
	}
	switch verb {
	case "list", "show", "review", "allow", "on", "off", "forget", "set":
	default:
		return "", given.Wrong("/extensions project takes list, show, allow, on, off, forget or set.")
	}
	locals, refused := host.Locals(cfg, folder)
	if verb == "list" {
		if len(given.Words) > 0 {
			return "", given.Wrong("/extensions project lists every extension of the project, and takes no name.")
		}
		return projectsSaid(ctx, host, cfg, folder, locals, refused), nil
	}
	if verb != "set" {
		if _, err := given.One("Name one extension of the project, as /extensions project lists it."); err != nil {
			return "", err
		}
	} else if len(given.Words) < 2 {
		return "", given.Wrong("Name an extension of the project and one of its settings, then the value it takes.")
	}
	name := given.Words[0]
	at := slices.IndexFunc(locals, func(l *extensions.Local) bool { return l.Extension.Name == name })
	if at < 0 {
		return "", given.Wrong("The project has no extension " + name + ". /extensions project lists those it has.")
	}
	l := locals[at]
	switch verb {
	case "set":
		key := given.Words[1]
		settings := host.PlaceSettings(l)
		known := slices.IndexFunc(settings, func(s extensions.PlaceSetting) bool { return s.Key == key })
		if known < 0 {
			var keys []string
			for _, s := range settings {
				keys = append(keys, s.Key)
			}
			if len(keys) == 0 {
				return "", given.Wrong(l.Extension.Title() + " declares no settings.")
			}
			return "", given.Wrong(l.Extension.Title() + " has no setting " + key + ". It has " + strs.And(keys) + ".")
		}
		value, err := host.ReadPlaceSetting(l.Extension, key, given.Rest(2))
		if err != nil {
			return "", err
		}
		if err := host.SetPlaceSetting(cfg, l.Extension, key, value); err != nil {
			return "", err
		}
		if value == nil {
			return settings[known].Title + " of " + l.Extension.Title() + " is back to its default.", nil
		}
		return "Set " + settings[known].Title + " of " + l.Extension.Title() + ".", nil
	case "allow":
		if err := host.AllowPlace(cfg, folder, l.Found.Dir, true); err != nil {
			return "", err
		}
		return "Allowed " + l.Extension.Title() + " of this project, for its files as they are. It asks again once they change.", nil
	case "on", "off":
		if err := host.TurnPlace(cfg, l.Found.Dir, verb == "on"); err != nil {
			return "", err
		}
		return l.Extension.Title() + " of this project is " + verb + ".", nil
	case "forget":
		if err := host.ForgetPlace(cfg, l.Found.Dir); err != nil {
			return "", err
		}
		return "Forgot what you said of " + l.Extension.Title() + " of this project. The next session working here asks again.", nil
	}
	// Show, and review as its other word
	return strings.Join(host.PlaceReview(ctx, cfg, l), "\n"), nil
}

// The extensions of the project as words: each with how it stands and why, the folders left out, and what allows one
func projectsSaid(ctx context.Context, host *extensions.Extensions, cfg *config.Config, folder string, locals []*extensions.Local,
	refused []places.Refused) string {
	if len(locals) == 0 && len(refused) == 0 {
		return "The project at " + places.Root(folder) + " keeps no extensions in a folder " + places.Holder + "."
	}
	var out strings.Builder
	out.WriteString("**Extensions of the project at " + places.Root(folder) + "**\n")
	for _, l := range locals {
		out.WriteString("- **" + l.Extension.Title() + "** — " + l.State)
		if l.Why != "" && l.State != extensions.PlaceOn {
			out.WriteString(": " + l.Why)
		}
		if l.Replaces {
			out.WriteString(" It takes the place of the one you installed here.")
		}
		out.WriteString("\n")
		if l.State == extensions.PlaceWaiting || l.State == extensions.PlaceChanged {
			for _, line := range host.PlaceReview(ctx, cfg, l) {
				out.WriteString("  - " + line + "\n")
			}
			out.WriteString("  Allow it with `/extensions project allow " + l.Extension.Name + "`.\n")
		}
	}
	for _, r := range refused {
		out.WriteString("- ✗ " + r.Dir + ": " + r.Why + "\n")
	}
	return strings.TrimSpace(out.String())
}
