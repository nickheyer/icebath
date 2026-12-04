package prompt

import (
	"context"
	"strconv"
	"strings"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/projects/tools"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most folders of a project the section lists, the main one first. The others are counted after them
const listed = 10

// The section naming the project the session's folder lies in, for every session whose folder lies in one
type sections struct {
	projects *projects.Projects
}

func Register(registry *prompt.Registry, host *projects.Projects) {
	registry.Register(sections{projects: host})
}

// The project the session's folder lies in: its name and slug, what it is for, its folders, and how to work in another one when the
// session has the tool that moves it. None for a folder in no project. Each text is on one line, a path holding a control character is
// quoted, and a name, what it is for or a label that reads like instructions to the agent is left out, the user told
func (s sections) Sections(_ context.Context, env *prompt.Env) ([]prompt.Section, error) {
	if env.Cwd == "" {
		return nil, nil
	}
	project, ok := s.projects.Of(env.Cwd)
	if !ok {
		return nil, nil
	}
	lines := []string{"# This session's project"}
	if steers(project.Name) == "" {
		lines = append(lines, "This session works in the project "+strs.Line(project.Name)+" (slug "+project.Slug+"), one of the named "+
			"groups of folders the user keeps on this computer.")
	} else {
		lines = append(lines, "This session works in the project with the slug "+project.Slug+", one of the user's named folder groups "+
			"on this computer.")
		env.Flag(prompt.Found{Source: prompt.SourceProject, From: "the name of the project " + project.Slug, Threats: []string{steers(project.Name)},
			Did: prompt.DidRemove, See: "/projects rename gives it another."})
	}
	if description := strs.Line(project.Description); description != "" {
		if pattern := steers(project.Description); pattern == "" {
			lines = append(lines, "It is for: "+description)
		} else {
			lines = append(lines, "It is for: [removed because it matches "+pattern+", a text pattern that could steer the agent]")
			env.Flag(prompt.Found{Source: prompt.SourceProject, From: "what the project " + project.Slug + " is for", Threats: []string{pattern},
				Did: prompt.DidRemove, See: "/projects describe says it again."})
		}
	}
	lines = append(lines, "Its folders, the main one first:")
	for i, folder := range project.Folders {
		if i == listed {
			more := "- and " + strs.Count(len(project.Folders)-listed, "more folder")
			if env.Offers(tools.Name) {
				more += ", which " + tools.Name + " with action list shows"
			}
			lines = append(lines, more)
			break
		}
		path := folder.Path
		if strings.ContainsFunc(path, unicode.IsControl) {
			path = strconv.Quote(path)
		}
		line := "- " + path
		if label := strs.Line(folder.Label); label != "" && steers(folder.Label) == "" {
			line += ", " + label
		} else if label != "" {
			env.Flag(prompt.Found{Source: prompt.SourceProject, From: "the label for the folder " + fsx.Tilde(folder.Path) + " in the project " +
				project.Slug, Threats: []string{steers(folder.Label)}, Did: prompt.DidRemove, See: "/projects label changes it."})
		}
		if i == 0 {
			line += ", main folder"
		}
		if !fsx.IsDir(folder.Path) {
			line += ", gone from this computer"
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

// Pattern of text that could steer the agent the text matches, such as an instruction to ignore its rules, as the prompt's scan of
// project instructions finds it. Empty for plain text
func steers(text string) string {
	if found := prompt.Threats(text, prompt.Context); len(found) > 0 {
		return found[0]
	}
	return ""
}
