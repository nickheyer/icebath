package server

import (
	"context"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/extensions/places"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

func (s *service) Projects(ctx context.Context, request *extensionsv1.ProjectsRequest) (*extensionsv1.ProjectsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.projects(ctx, cfg, strings.TrimSpace(request.GetFolder())), nil
}

// projects returns extensions discovered in folder along with approved extensions from other projects.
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
		state, why := extensions.PlaceOn, "Approved."
		if !a.On {
			state, why = extensions.PlaceOff, "Disabled."
		}
		out.Agreed = append(out.Agreed, &extensionsv1.ProjectExtension{Name: a.Name, Title: a.Name, Dir: a.Dir, Root: a.Root, State: state,
			Why: why, Running: running[a.Dir]})
	}
	return out
}

// projectExtension converts a discovered local extension into the protobuf representation.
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

// project handles /extensions project subcommands (list, show, review, allow, on, off, forget, set).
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
		return "Project extensions are disabled for this profile. Enable Project extensions with /settings extensions.projects.", nil
	}
	if folder == "" {
		return "", given.Wrong("No working directory is active for this session. Run this command inside a project directory.")
	}
	switch verb {
	case "list", "show", "review", "allow", "on", "off", "forget", "set":
	default:
		return "", given.Wrong("/extensions project accepts list, show, allow, on, off, forget, or set.")
	}
	locals, refused := host.Locals(cfg, folder)
	if verb == "list" {
		if len(given.Words) > 0 {
			return "", given.Wrong("/extensions project list does not accept an extension name.")
		}
		return projectsSaid(ctx, host, cfg, folder, locals, refused), nil
	}
	if verb != "set" {
		if _, err := given.One("Specify one project extension from /extensions project list."); err != nil {
			return "", err
		}
	} else if len(given.Words) < 2 {
		return "", given.Wrong("Specify a project extension, setting key, and value.")
	}
	name := given.Words[0]
	at := slices.IndexFunc(locals, func(l *extensions.Local) bool { return l.Extension.Name == name })
	if at < 0 {
		return "", given.Wrong("Project extension " + name + " not found. Run /extensions project to list available extensions.")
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
				return "", given.Wrong(l.Extension.Title() + " does not define any settings.")
			}
			return "", given.Wrong(l.Extension.Title() + " does not have a " + key + " setting. Available: " + strs.And(keys) + ".")
		}
		value, err := host.ReadPlaceSetting(l.Extension, key, given.Rest(2))
		if err != nil {
			return "", err
		}
		if err := host.SetPlaceSetting(cfg, l.Extension, key, value); err != nil {
			return "", err
		}
		if value == nil {
			return "Reset " + settings[known].Title + " for " + l.Extension.Title() + " to its default.", nil
		}
		return "Updated " + settings[known].Title + " for " + l.Extension.Title() + ".", nil
	case "allow":
		if err := host.AllowPlace(cfg, folder, l.Found.Dir, true); err != nil {
			return "", err
		}
		return "Approved " + l.Extension.Title() + " for this project's current files. Approval will be requested again if files change.", nil
	case "on", "off":
		if err := host.TurnPlace(cfg, l.Found.Dir, verb == "on"); err != nil {
			return "", err
		}
		return l.Extension.Title() + " is now " + verb + " for this project.", nil
	case "forget":
		if err := host.ForgetPlace(cfg, l.Found.Dir); err != nil {
			return "", err
		}
		return "Cleared saved approval for " + l.Extension.Title() + " in this project. The next session will prompt again.", nil
	}
	// Handle show and its alias review.
	return strings.Join(host.PlaceReview(ctx, cfg, l), "\n"), nil
}

// projectsSaid formats discovered and refused project extensions as markdown.
func projectsSaid(ctx context.Context, host *extensions.Extensions, cfg *config.Config, folder string, locals []*extensions.Local,
	refused []places.Refused) string {
	if len(locals) == 0 && len(refused) == 0 {
		return "No extensions found in " + places.Holder + " under " + places.Root(folder) + "."
	}
	var out strings.Builder
	out.WriteString("**Project extensions in " + places.Root(folder) + "**\n")
	for _, l := range locals {
		out.WriteString("- **" + l.Extension.Title() + "** - " + l.State)
		if l.Why != "" && l.State != extensions.PlaceOn {
			out.WriteString(": " + l.Why)
		}
		if l.Replaces {
			out.WriteString(" Overrides the globally installed copy here.")
		}
		out.WriteString("\n")
		if l.State == extensions.PlaceWaiting || l.State == extensions.PlaceChanged {
			for _, line := range host.PlaceReview(ctx, cfg, l) {
				out.WriteString("  - " + line + "\n")
			}
			out.WriteString("  Approve with `/extensions project allow " + l.Extension.Name + "`.\n")
		}
	}
	for _, r := range refused {
		out.WriteString("- ✗ " + r.Dir + ": " + r.Why + "\n")
	}
	return strings.TrimSpace(out.String())
}
