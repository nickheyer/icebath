package prompt

import (
	"context"
	"strconv"
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/projects/tools"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum number of project folders listed in the prompt before summarizing the rest
const listed = 10

// Injects the active project context when the session cwd belongs to a project
type sections struct {
	projects *projects.Projects
}

func Register(registry *prompt.Registry, host *projects.Projects) {
	registry.Register(sections{projects: host})
}

// Builds the prompt section for the project containing env.Cwd, stripping any suspicious text
func (s sections) Sections(_ context.Context, env *prompt.Env) ([]prompt.Section, error) {
	if env.Cwd == "" {
		return nil, nil
	}
	project, ok := s.projects.Of(env.Cwd)
	if !ok {
		return nil, nil
	}
	lines := []string{"# This session's project"}
	if steers(env, project.Name) == "" {
		lines = append(lines, "This session is in project "+strs.Line(project.Name)+" (slug "+project.Slug+"), a user-configured folder group.")
	} else {
		lines = append(lines, "This session is in project "+project.Slug+", a user-configured folder group.")
		env.Flag(prompt.Found{Source: prompt.SourceProject, From: "project " + project.Slug + " name", Threats: []string{steers(env, project.Name)},
			Did: prompt.DidRemove, See: "/projects rename sets a different name."})
	}
	if description := strs.Line(project.Description); description != "" {
		if pattern := steers(env, project.Description); pattern == "" {
			lines = append(lines, "It is for: "+description)
		} else {
			lines = append(lines, "It is for: [removed because it matches "+pattern+", a text pattern that could steer the agent]")
			env.Flag(prompt.Found{Source: prompt.SourceProject, From: "project " + project.Slug + " description", Threats: []string{pattern},
				Did: prompt.DidRemove, See: "/projects describe updates it."})
		}
	}
	lines = append(lines, "Folders (main folder first):")
	for i, folder := range project.Folders {
		if i == listed {
			more := "- and " + strs.Count(len(project.Folders)-listed, "more folder")
			if env.Offers(tools.Name) {
				more += ", viewable via " + tools.Name + " action list"
			}
			lines = append(lines, more)
			break
		}
		path := folder.Path
		if strings.ContainsFunc(path, unicode.IsControl) {
			path = strconv.Quote(path)
		}
		line := "- " + path
		if label := strs.Line(folder.Label); label != "" && steers(env, folder.Label) == "" {
			line += ", " + label
		} else if label != "" {
			env.Flag(prompt.Found{Source: prompt.SourceProject, From: "the label for the folder " + fsx.Tilde(folder.Path) + " in the project " +
				project.Slug, Threats: []string{steers(env, folder.Label)}, Did: prompt.DidRemove, See: "/projects label changes it."})
		}
		if i == 0 {
			line += ", main folder"
		}
		if !fsx.IsDir(folder.Path) {
			line += ", missing from this computer"
		}
		lines = append(lines, line)
	}
	if env.Offers(tools.Name) {
		lines = append(lines, "To work in a different project, call "+tools.Name+" with action switch: it moves this session into "+
			"that project's main folder. A cd in the terminal only changes the starting folder for commands and file tools, and this session "+
			"stays in this project.")
	}
	return []prompt.Section{{Tier: prompt.Project, Name: "projects", Text: strings.Join(lines, "\n")}}, nil
}

// steers returns the first prompt-injection threat pattern text matches under env's scanner, or "" when it matches none.
func steers(env *prompt.Env, text string) string {
	if found := env.Threats(text, prompt.Context); len(found) > 0 {
		return found[0]
	}
	return ""
}
