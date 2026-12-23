package server

import (
	"cmp"
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	projectsconfig "github.com/lotekrelay/icebath/v2/internal/projects/config"
	projectsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/projects/v1"
)

// Pickers lists the projects of a profile for the setting that picks the one new sessions start in.
func (s *service) Pickers() []config.Picker {
	return []config.Picker{{Kind: projectsconfig.PickProject, Search: true, Sole: true, Choices: s.pickProjects}}
}

// pickProjects lists each project that is not archived with its main folder, and says so when that folder is missing from the
// server's computer.
func (s *service) pickProjects(ctx context.Context, cfg *config.Config, _ config.PickerQuery) (config.PickerResult, error) {
	var result config.PickerResult
	listed, err := s.List(ctx, &projectsv1.ListRequest{Profile: cfg.Profile()})
	if err != nil {
		return result, err
	}
	for _, project := range listed.GetProjects() {
		option := config.PickerOption{Value: project.GetId(), Title: cmp.Or(project.GetName(), project.GetId())}
		if folders := project.GetFolders(); len(folders) > 0 {
			option.About = folders[0].GetPath()
			if folders[0].GetMissing() {
				option.About += ", missing from this computer"
			}
		}
		result.Options = append(result.Options, option)
	}
	return result, nil
}
