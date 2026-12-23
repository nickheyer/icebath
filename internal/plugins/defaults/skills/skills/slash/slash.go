package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/server"
	hub "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/skills/skills"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type commands struct {
	skills *skills.Registry
	// Commands registered before skills. Skill commands cannot take their names.
	earlier *slash.Registry
	// Skills hub for registries, installs, updates, and taps
	hub *hub.Hub
	// Prompt registry used to rebuild a session's system prompt when a skills change should apply at once
	prompts *prompt.Registry
	// Verb layer SkillsService shares for showing, toggling and trusting skills and for bundles
	verbs *server.Verbs
}

// Register installs built-in skill slash commands while protecting pre-existing command names.
func Register(registry *slash.Registry, skillset *skills.Registry, skillsHub *hub.Hub, prompts *prompt.Registry,
	verbs *server.Verbs) skills.TakenIn {
	c := &commands{skills: skillset, earlier: registry.Snapshot(), hub: skillsHub, prompts: prompts, verbs: verbs}
	registry.Register(c)
	return c.taken
}

// taken reports names already claimed in cfg by built-in commands or earlier non-project commands.
func (c *commands) taken(cfg *config.Config) skills.Taken {
	names := map[string]bool{}
	for _, command := range slices.Concat(c.earlier.Commands(cfg), c.own()) {
		// Project-scoped commands do not block global skill command names.
		if len(command.Folders) > 0 {
			continue
		}
		names[command.Name] = true
		for _, alias := range command.Aliases {
			names[alias] = true
		}
	}
	return func(name string) bool {
		return names[name]
	}
}

func (c *commands) own() []slash.Command {
	return []slash.Command{
		{Name: "reload-skills", Aliases: []string{"reload_skills"}, Help: "Reload skills directories", Run: c.reload},
		{Name: "bundles", Usage: bundlesUsage, Help: "List, show, create, rename and delete skill bundles", Run: c.bundles,
			// A chat app may list and read bundles, but only an icebath client changes which commands a profile offers.
			Who: []slash.Who{{Verbs: []string{"create", "rename", "delete"}, Callers: slash.Clients,
				Because: "changes this profile's skill bundles"}}},
		{Name: "learn", Usage: "<what to learn from>", Help: "Create a skill from a folder, URL, or session", Run: c.learn},
		{Name: "skills", UiAction: slash.OpenView("skills"), Usage: skillsUsage, Help: "Browse, install, and manage skills, and review pending skill changes", Run: c.waiting,
			Who: skillsWho()},
	}
}

// Commands returns built-in skill commands followed by skill and bundle slash commands
// for the profile and its trusted project directories.
func (c *commands) Commands(cfg *config.Config) []slash.Command {
	out := c.own()
	// A hosted agent cannot load this computer's skills, so skill and bundle commands are not offered to it.
	if _, hosted := terminal.Hosted(cfg); hosted {
		return out
	}
	taken := c.taken(cfg)
	profile := c.skills.Scope(cfg, "")
	table := slashTable(profile, taken)
	// Maps trusted project skill command keys to their project directory names.
	projects := map[string]string{}
	for _, entry := range profile.TrustedDirs() {
		root := fsx.ExpandHome(entry)
		if !filepath.IsAbs(root) {
			continue
		}
		for key, command := range slashTable(c.skills.Scope(cfg, root), taken) {
			if _, have := table[key]; !have {
				table[key], projects[key] = command, filepath.Base(root)
			}
		}
	}
	// Per-surface enabled states for skills in this profile.
	standings := make([]skills.Standing, len(skills.Surfaces))
	for i, surface := range skills.Surfaces {
		standings[i] = profile.Standing(surface.Name)
	}
	// Usage counts and bundled origins used to rank skill commands.
	usage, err := profile.Usage()
	if err != nil {
		usage = map[string]*skills.Record{}
	}
	origins := profile.Origins()
	for _, key := range slices.Sorted(maps.Keys(table)) {
		command := table[key]
		help := command.Description
		if len(command.Skills) > 0 {
			bundle := "a bundle with " + strs.Count(len(command.Skills), "skill")
			if help = strings.TrimRight(strings.TrimSpace(help), "."); help == "" {
				help = "Load " + bundle
			} else {
				help += ", " + bundle
			}
		}
		if project := projects[key]; project != "" {
			help = cmp.Or(strings.TrimRight(strings.TrimSpace(help), "."), "Skill") + " (from project " + project + ")"
		}
		// Exclude commands disabled on a specific surface from that surface's command list.
		var off []string
		for i, surface := range skills.Surfaces {
			if len(command.Skills) == 0 && standings[i].State(command.Name, command.Name) == skills.OffHere {
				off = append(off, surface.Name)
			}
		}
		var uses int64
		if record := usage[command.Name]; record != nil {
			uses = record.Count()
		}
		bundled, _ := origins.Bundled(command.Name)
		out = append(out, slash.Command{Name: key, Usage: "[instruction]", Help: help, Skill: true, Off: off, Bundle: len(command.Skills) > 0,
			Bundled: bundled && len(command.Skills) == 0, Uses: uses,
			Run: func(ctx context.Context, call *slash.Call) (string, error) { return c.invoke(ctx, key, call) }})
	}
	return out
}

// slashTable returns skill and bundle slash commands for scope, falling back to only skills on bundle error.
func slashTable(scope *skills.Scope, taken skills.Taken) map[string]skills.Command {
	table, err := scope.Slash(taken)
	if err != nil {
		return scope.Commands(taken)
	}
	return table
}

// scope resolves the session skills.Scope from the slash call configuration, working directory, and surface.
func (c *commands) scope(ctx context.Context, call *slash.Call) (*skills.Scope, error) {
	if call.Config == nil {
		return nil, errors.New("Skill commands only run inside a session.")
	}
	scope := c.skills.Scope(call.Config, call.Cwd)
	scope.Session, scope.Platform = call.SessionID, call.Platform
	return scope, scope.Seed(ctx)
}

// profile resolves the skills scope SkillsService acts in for the caller: the caller's profile with no session settings layered on it,
// and the session's working directory for project skills.
func (c *commands) profile(ctx context.Context, call *slash.Call) (*skills.Scope, error) {
	if call.Config == nil {
		return nil, errors.New("Skill commands only run inside a session.")
	}
	scope := c.skills.Scope(call.Config.In(call.Config.Profile()), call.Cwd)
	return scope, scope.Seed(ctx)
}

// invoke submits the resolved skill or bundle payload and user argument as a session message.
func (c *commands) invoke(ctx context.Context, key string, call *slash.Call) (string, error) {
	scope, err := c.scope(ctx, call)
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace("/" + key + " " + call.Argument)
	// Ask the profile's listening clients for secrets the invoked skills are missing before their content is sent.
	scope.Ask = c.skills.AskListening(scope.Config, call.SessionID)
	taken := c.taken(scope.Config)
	invocation, ok, err := scope.Invoke(ctx, line, taken)
	if err != nil {
		return "", err
	}
	if !ok {
		// Distinguish globally known commands that are disabled on the current app from unknown commands.
		if command, listed := slashTable(c.skills.Scope(scope.Config, scope.Cwd), taken)[key]; listed {
			return "", fmt.Errorf("/%s is turned off in this app. Turn it on here with /skills enable %s --here.", key, command.Name)
		}
		return "", fmt.Errorf("No skill or bundle named /%s is available in this session.", key)
	}
	if err := c.skills.Submit(ctx, call.SessionID, invocation.Message, line); err != nil {
		return "", err
	}
	if len(invocation.Missing) > 0 {
		return "Skipped missing skills: " + strings.Join(invocation.Missing, ", ") + ".", nil
	}
	return "", nil
}

func (c *commands) reload(ctx context.Context, call *slash.Call) (string, error) {
	scope, err := c.scope(ctx, call)
	if err != nil {
		return "", err
	}
	reloaded, err := scope.Reload(c.taken(scope.Config))
	if err != nil {
		return "", fmt.Errorf("Failed to reload skills: %s", strs.Sentence(err.Error()))
	}
	lines := []string{"**Skills reloaded**", ""}
	if len(reloaded.Added) == 0 && len(reloaded.Removed) == 0 {
		lines = append(lines, "No skills added or removed.")
	}
	for _, group := range []struct {
		header   string
		commands []skills.Command
	}{{"**Added skills:**", reloaded.Added}, {"**Removed skills:**", reloaded.Removed}} {
		if len(group.commands) == 0 {
			continue
		}
		lines = append(lines, group.header)
		for _, command := range group.commands {
			if command.Description != "" {
				lines = append(lines, fmt.Sprintf("- %s: %s", command.Key, command.Description))
			} else {
				lines = append(lines, "- "+command.Key)
			}
		}
	}
	lines = append(lines, "", strs.Agreeing(reloaded.Total, "skill command", "is", "are")+" available.")
	return strings.Join(lines, "\n"), nil
}

func (c *commands) learn(ctx context.Context, call *slash.Call) (string, error) {
	scope, err := c.scope(ctx, call)
	if err != nil {
		return "", err
	}
	request := skills.Learn(call.Argument, skills.IndexWidth(scope.Config))
	return "", c.skills.Submit(ctx, call.SessionID, request, strings.TrimSpace("/learn "+call.Argument))
}
