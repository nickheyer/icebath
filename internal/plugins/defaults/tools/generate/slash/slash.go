package slash

import (
	"context"
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	generateserver "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/generate/server"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Usages of /images and /videos.
const (
	imagesUsage = "[@profile] [status | auto | <service> | models [<service>] | model <id> | <words to search>]"
	videosUsage = "[@profile] [status | on | off | auto | <service> | models [<service>] | model <id> | <words to search>]"
)

type commands struct {
	services *generation.Generation
	// What GenerateService does, which /images and /videos do too.
	verbs *generateserver.Verbs
}

// Register adds /images and /videos to registry. services lists the generation services of each kind and how each stands, and verbs
// are what GenerateService does to choose them.
func Register(registry *slash.Registry, services *generation.Generation, verbs *generateserver.Verbs) {
	c := commands{services: services, verbs: verbs}
	// Choosing the service hands it the agent's prompts on the profile's keys, choosing its model writes the setting the service makes
	// with, and turning videos on gives the agent a tool, which GenerateService.Choose, Model and Videos hold to CanLower. Choosing a
	// service by its name is held where the verb finds the service (verb), since a word names one only when a service has that name.
	images := slash.Command{Name: "images", Aliases: []string{"imagegen"}, Usage: imagesUsage,
		Help: "Choose which service makes images for the agent, and its model", LocalOnly: true, Sessionless: true, ReadOnly: true,
		UiAction: slash.OpenView("images"), Run: c.kind(generation.Image), Who: []slash.Who{
			{Verbs: []string{"auto"}, Except: []string{"auto * ..."}, Grant: server.CanLower,
				Because: "chooses the service the agent's image prompts go to"},
			{Verbs: []string{"model"}, Grant: server.CanLower, Because: "changes the model the agent makes images with"}}}
	videos := slash.Command{Name: "videos", Aliases: []string{"videogen"}, Usage: videosUsage,
		Help: "Turn video generation on or off, and choose which service makes videos for the agent", LocalOnly: true, Sessionless: true,
		ReadOnly: true, UiAction: slash.OpenView("videos"), Run: c.kind(generation.Video), Who: []slash.Who{
			{Verbs: []string{"auto"}, Except: []string{"auto * ..."}, Grant: server.CanLower,
				Because: "chooses the service the agent's video prompts go to"},
			{Verbs: []string{"on", "off"}, Except: []string{"on * ...", "off * ..."}, Grant: server.CanLower,
				Because: "turns the agent's video tool on or off"},
			{Verbs: []string{"model"}, Grant: server.CanLower, Because: "changes the model the agent makes videos with"}}}
	registry.Register(slash.Commands{images, videos})
}

// kind returns what the command of kind runs: how the services stand when bare, or what its verb says.
func (c commands) kind(kind generation.Kind) func(ctx context.Context, call *slash.Call) (string, error) {
	name, usage := strs.Plural(string(kind)), imagesUsage
	if kind == generation.Video {
		usage = videosUsage
	}
	return func(ctx context.Context, call *slash.Call) (string, error) {
		cfg, rest := call.Config, strings.TrimSpace(call.Argument)
		if named, after := profile.Split(rest); named != "" {
			reached, err := views.Profile(ctx, cfg, named)
			if err != nil {
				return "", err
			}
			cfg, rest = reached, strings.TrimSpace(after)
		}
		words, err := strs.Chat(rest)
		if err != nil {
			return slash.Answered("", slash.Wrong(name, usage, err.Error()))
		}
		var args []string
		for _, word := range words {
			args = append(args, word.Text)
		}
		if len(args) > 0 && slash.Helping(args[0]) {
			return guide(kind), nil
		}
		return slash.Answered(c.verb(ctx, cfg, kind, name, usage, args))
	}
}

// verb does what the words given to the command of kind say.
func (c commands) verb(ctx context.Context, cfg *config.Config, kind generation.Kind, name, usage string, args []string) (string, error) {
	verb := ""
	if len(args) > 0 {
		verb = strings.ToLower(args[0])
	}
	switch {
	case verb == "" || verb == "status" && len(args) == 1:
		return c.standing(cfg, kind), nil
	case verb == "auto" && len(args) == 1:
		return c.verbs.Choose(cfg, kind, "")
	case (verb == "on" || verb == "off") && len(args) == 1 && kind == generation.Video:
		return c.verbs.Videos(cfg, verb == "on")
	case verb == "models" && len(args) <= 2:
		service := ""
		if len(args) == 2 {
			service = args[1]
		}
		return c.models(ctx, cfg, kind, service)
	case verb == "model":
		if len(args) != 2 {
			return "", slash.Wrong(name, usage, "Name one model ID, or default for the service's own default. /"+name+" models lists them.")
		}
		model := args[1]
		if strings.EqualFold(model, "default") {
			model = ""
		}
		return c.verbs.Model(ctx, cfg, kind, "", model)
	}
	if service, ok := c.services.Service(cfg, kind, verb); ok && len(args) == 1 {
		// Choosing a service by its name is held as GenerateService.Choose is, here and not by a rule (Register).
		if err := server.Demand(ctx, server.CanLower, "/"+name+" "+verb); err != nil {
			return "", err
		}
		return c.verbs.Choose(cfg, kind, service.Name)
	}
	return c.matching(cfg, kind, strings.Join(args, " ")), nil
}

// standing says whether generation of kind is on, which service serves it, and how every service of the kind stands.
func (c commands) standing(cfg *config.Config, kind generation.Kind) string {
	standing := c.services.Standing(cfg, kind)
	noun := string(kind)
	var lines []string
	switch serving := standing.Serving(); {
	case !generation.On(cfg, kind):
		lines = append(lines, strs.Capital(noun)+" generation is off. Turn it on with /videos on.")
	case serving == "":
		lines = append(lines, "No "+noun+" generation service is ready.")
	default:
		lines = append(lines, strs.Capital(noun)+" generation uses "+serving+".")
	}
	if hindrance := standing.Hindrance(); hindrance != "" {
		lines = append(lines, hindrance)
	}
	for i, service := range standing.Services {
		lines = append(lines, "- "+strs.Filled(service.Title, service.Name)+" ("+service.Name+"): "+standing.State(i).String())
	}
	command := "/" + strs.Plural(noun)
	return strings.Join(append(lines, "", command+" <service> chooses one, and "+command+" models lists the models of the one in use."), "\n")
}

// matching lists the services of kind whose name, title or description holds every one of the words, with how each stands.
func (c commands) matching(cfg *config.Config, kind generation.Kind, words string) string {
	standing := c.services.Standing(cfg, kind)
	var lines []string
	for i, service := range standing.Services {
		text := strings.ToLower(service.Name + " " + service.Title + " " + service.About(kind))
		found := true
		for _, word := range strings.Fields(strings.ToLower(words)) {
			if !strings.Contains(text, word) {
				found = false
				break
			}
		}
		if found {
			lines = append(lines, "- "+strs.Filled(service.Title, service.Name)+" ("+service.Name+"): "+standing.State(i).String()+". "+
				strs.Full(service.About(kind)))
		}
	}
	if len(lines) == 0 {
		return "No " + string(kind) + " service matches " + strs.Typed(words) + ". Run /" + strs.Plural(string(kind)) + " for every one."
	}
	return strings.Join(append([]string{strs.Agreeing(len(lines), string(kind)+" service", "matches", "match") + " " + strs.Typed(words) + ":"},
		lines...), "\n")
}

// models lists the models the named service of kind offers, the service in use when name is empty, and the one it makes with now.
func (c commands) models(ctx context.Context, cfg *config.Config, kind generation.Kind, name string) (string, error) {
	listed, err := c.verbs.Models(ctx, cfg, kind, name)
	if err != nil {
		return "", err
	}
	var service generation.Service
	if name == "" {
		if service, err = c.services.Active(cfg, kind); err != nil {
			return "", err
		}
	} else {
		service, _ = c.services.Service(cfg, kind, name)
	}
	current := service.Model(cfg, kind)
	if len(listed.GetModels()) == 0 {
		if current == "" {
			current = listed.GetDefault()
		}
		if current == "" {
			return service.Title + " lists no models and uses its own.", nil
		}
		return service.Title + " lists no models. It makes " + strs.Plural(string(kind)) + " with " + current + ".", nil
	}
	lines := []string{fmt.Sprintf("%s offers %s:", service.Title, strs.Count(len(listed.GetModels()), "model"))}
	for _, m := range listed.GetModels() {
		line := "- `" + m.GetId() + "`"
		if title := strings.TrimSpace(m.GetTitle()); title != "" && title != m.GetId() {
			line += " " + title
		}
		var facts []string
		for _, fact := range []string{m.GetStrengths(), m.GetSpeed(), m.GetPrice()} {
			if fact = strings.TrimSuffix(strings.TrimSpace(fact), "."); fact != "" {
				facts = append(facts, fact)
			}
		}
		if len(facts) > 0 {
			line += ": " + strings.Join(facts, ", ")
		}
		switch {
		case current != "" && m.GetId() == current:
			line += " (in use)"
		case current == "" && m.GetId() == listed.GetDefault():
			line += " (in use, the default)"
		}
		lines = append(lines, line)
	}
	return strings.Join(append(lines, "", "/"+strs.Plural(string(kind))+" model <id> chooses one."), "\n"), nil
}

// guide describes the verbs of the command of kind.
func guide(kind generation.Kind) string {
	command := "/" + strs.Plural(string(kind))
	lines := []string{"**" + command + "** chooses which service makes " + strs.Plural(string(kind)) + " for the agent, and its model.", "",
		"- bare or `status`: which service is in use and how every service stands"}
	if kind == generation.Video {
		lines = append(lines, "- `on` and `off`: turn video generation on or off")
	}
	lines = append(lines, "- `auto`: use the first ready service",
		"- `<service>`: use that service",
		"- `models [<service>]`: the models of a service, the one in use when you name none",
		"- `model <id>`: make with that model of the service in use, or `model default` for its own default",
		"- `<words>`: the services whose name or description holds the words", "",
		"Start with @profile to act on another profile.")
	return strings.Join(lines, "\n")
}
