package projects

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// Inventory is the prompt registrant that names the project owning a session's folder in the session inventory.
type Inventory struct {
	Projects *Projects
}

// Sections adds nothing to the system prompt; the registrant only fills the session inventory.
func (Inventory) Sections(context.Context, *prompt.Env) ([]prompt.Section, error) { return nil, nil }

// Volatile names the unarchived project owning the session folder (the deepest one), or none, on every build, since a folder joins or
// leaves a project at any time. A hosted agent's folder is in its sandbox, so no project on this computer owns it.
func (i Inventory) Volatile(_ context.Context, env *prompt.Env, into *prompt.Inventory) error {
	into.Project = nil
	if _, hosted := terminal.Hosted(env.Config); hosted {
		return nil
	}
	if project, ok := i.Projects.Of(env.Cwd); ok {
		into.Project = &prompt.InventoryProject{ID: project.ID, Name: project.Name, Path: project.Main()}
	}
	return nil
}
