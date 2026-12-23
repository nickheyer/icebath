package doctor

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type checks struct {
	projects *projects.Projects
}

// Register adds checks for projects.json and configured project folders.
func Register(host *doctor.Doctor, pj *projects.Projects) {
	host.Register(checks{projects: pj})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "projects.folders", Title: "Projects", Area: doctor.AreaStorage, Order: 30, Run: c.folders}}
}

// folders verifies that projects.json loads and all non-archived project folders exist on disk.
func (c checks) folders(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	listed, err := c.projects.List(false)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Projects file cannot be read", Detail: doctor.Said(err), Key: "unread",
			Fix: "Fix or remove projects.json in the icebath folder."}}, nil
	}
	active, hasActive := c.projects.Active(cfg)
	var out []doctor.Finding
	for _, project := range listed {
		for i, folder := range project.Folders {
			if fsx.IsDir(folder.Path) {
				continue
			}
			finding := doctor.Finding{Status: doctor.Warn, Text: "Missing folder in project " + project.Name, Detail: folder.Path,
				Key: "gone:" + project.Slug + ":" + folder.Path, Fix: "Restore the folder or remove it from the project in /projects."}
			if i == 0 {
				finding.Text = "Missing main folder for project " + project.Name
				finding.Fix = "Restore the folder or set another main folder in /projects."
				if hasActive && active.ID == project.ID {
					finding.Status = doctor.Fail
				}
			}
			if len(project.Folders) > 1 && i > 0 {
				id, path := project.ID, folder.Path
				finding.Repair = func(ctx context.Context) (string, error) {
					_, err := c.projects.RemoveFolder(ctx, id, path)
					return "Removed " + path + " from project " + project.Name, err
				}
			}
			out = append(out, finding)
		}
	}
	return out, nil
}
