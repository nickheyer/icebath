package terminal

import (
	"cmp"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// keptFolders returns the folders on this computer that hold a persistent container's /root and /workspace once the container for key
// stopped, and the container user's home, or nil when containers are not persistent. Only folders a container created are returned:
// /workspace has none when the host working folder or a volume took that path.
func keptFolders(cfg *config.Config, key string) ([]terminal.Mount, string) {
	resources, err := terminal.SandboxResources(cfg)
	if err != nil || !resources.Persistent {
		return nil, ""
	}
	dir, err := terminal.SandboxDir(cfg)
	if err != nil {
		return nil, ""
	}
	folder := filepath.Join(dir, "docker", terminal.SafeName(cmp.Or(terminal.Task(cfg, name, key), "default")))
	var binds []terminal.Mount
	if home := filepath.Join(folder, "home"); fsx.IsDir(home) {
		binds = append(binds, terminal.Mount{Host: home, Sandbox: "/root"})
	}
	if workspace := filepath.Join(folder, "workspace"); fsx.IsDir(workspace) {
		binds = append(binds, terminal.Mount{Host: workspace, Sandbox: "/workspace"})
	}
	return binds, "/root"
}
