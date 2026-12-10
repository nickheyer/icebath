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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct {
	skills *skills.Registry
	// The commands as they stood before the skills' were registered, whose names a skill's command never takes
	earlier *slash.Registry
}

// Registers the commands of skills, the commands registered before them kept from skills. What says a name is taken in a profile
func Register(registry *slash.Registry, skillset *skills.Registry) skills.TakenIn {
	c := &commands{skills: skillset, earlier: registry.Snapshot()}
	registry.Register(c)
	return c.taken
}

// Names taken in the profile of the settings: those of the commands registered before the skills', read now so the quick commands and
// plugin commands of the profile count, and those of the skills' own commands
func (c *commands) taken(cfg *config.Config) skills.Taken {
	names := map[string]bool{}
	for _, command := range slices.Concat(c.earlier.Commands(cfg), c.own()) {
		// A command of a project takes no name from the commands of the skills, which every session has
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
		{Name: "reload-skills", Aliases: []string{"reload_skills"}, Help: "Read the skills folders again", Run: c.reload},
		{Name: "bundles", Help: "List the skill bundles", Run: c.bundles},
		{Name: "learn", Usage: "<what to learn from>", Help: "Make a skill from a folder, a page or this session", Run: c.learn},
		{Name: "skills", Usage: waitingUsage, Help: "Review the changes to skills that wait for your approval", Run: c.waiting},
	}
}

// The commands of skills, then the slash command of every skill and bundle of the profile of the settings, then those of the skills each
// project the profile trusts keeps in its own folder, which run in sessions working in that project. What they are never hangs on the
// folder this process was started in, which the sessions of other windows do not share
func (c *commands) Commands(cfg *config.Config) []slash.Command {
	out := c.own()
	taken := c.taken(cfg)
	profile := c.skills.Scope(cfg, "")
	table := slashTable(profile, taken)
	// Project of each command a trusted project brings, by its key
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
	// How skills stand in each app, read from the settings once for every command
	standings := make([]skills.Standing, len(skills.Surfaces))
	for i, surface := range skills.Surfaces {
		standings[i] = profile.Standing(surface.Name)
	}
	// How often each skill was used and which came with icebath, which the list of commands ranks skills by, read once for every command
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
			help = cmp.Or(strings.TrimRight(strings.TrimSpace(help), "."), "A skill") + ", of the project " + project
		}
		// A skill turned off in one app alone has its command left out of that app's list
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

// Slash commands of the skills and bundles of a scope, those of its skills alone when its bundles can't be read
func slashTable(scope *skills.Scope, taken skills.Taken) map[string]skills.Command {
	table, err := scope.Slash(taken)
	if err != nil {
		return scope.Commands(taken)
	}
	return table
}

// Scope of the session a command runs in: the settings of its profile with the session's own over them, the folder it works in and the
// surface it is shown on
func (c *commands) scope(ctx context.Context, call *slash.Call) (*skills.Scope, error) {
	if call.Config == nil {
		return nil, errors.New("Skill commands run only in a session.")
	}
	scope := c.skills.Scope(call.Config, call.Cwd)
	scope.Session, scope.Platform = call.SessionID, call.Platform
	return scope, scope.Seed(ctx)
}

// Sends the skills of a command, more skills it stacks and the user's instruction to the model as the user's message
func (c *commands) invoke(ctx context.Context, key string, call *slash.Call) (string, error) {
	scope, err := c.scope(ctx, call)
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace("/" + key + " " + call.Argument)
	taken := c.taken(scope.Config)
	invocation, ok, err := scope.Invoke(ctx, line, taken)
	if err != nil {
		return "", err
	}
	if !ok {
		// A command every app of the profile has that this one leaves out is of a skill turned off here alone
		if _, listed := slashTable(c.skills.Scope(scope.Config, scope.Cwd), taken)[key]; listed {
			return "", fmt.Errorf("/%s is off in this app. Turn it on in /skills.", key)
		}
		return "", fmt.Errorf("No skill or bundle named /%s is available in this session.", key)
	}
	if err := c.skills.Submit(ctx, call.SessionID, invocation.Message, line); err != nil {
		return "", err
	}
	if len(invocation.Missing) > 0 {
		return "These skills are missing, so they were left out: " + strings.Join(invocation.Missing, ", ") + ".", nil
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
		return "", fmt.Errorf("The skills could not be read again: %s", strs.Sentence(err.Error()))
	}
	lines := []string{"**Read the skills again**", ""}
	if len(reloaded.Added) == 0 && len(reloaded.Removed) == 0 {
		lines = append(lines, "No skill was added or removed.")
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

func (c *commands) bundles(ctx context.Context, call *slash.Call) (string, error) {
	scope, err := c.scope(ctx, call)
	if err != nil {
		return "", err
	}
	bundles, err := scope.BundleList()
	if err != nil {
		return "", fmt.Errorf("The skill bundles can't be read: %s", strs.Sentence(err.Error()))
	}
	if len(bundles) == 0 {
		return "No skill bundles yet.", nil
	}
	lines := []string{fmt.Sprintf("**%s:**", strs.Count(len(bundles), "skill bundle"))}
	for _, bundle := range bundles {
		said := strs.Count(len(bundle.Skills), "skill")
		if description := strings.TrimSpace(bundle.Description); description != "" {
			said = description + ", " + said
		}
		lines = append(lines, fmt.Sprintf("- `/%s`: %s", bundle.Slug, said))
	}
	return strings.Join(append(lines, "", "Type a bundle's command to load all its skills."), "\n"), nil
}

func (c *commands) learn(ctx context.Context, call *slash.Call) (string, error) {
	scope, err := c.scope(ctx, call)
	if err != nil {
		return "", err
	}
	request := skills.Learn(call.Argument, skills.IndexWidth(scope.Config))
	return "", c.skills.Submit(ctx, call.SessionID, request, strings.TrimSpace("/learn "+call.Argument))
}
