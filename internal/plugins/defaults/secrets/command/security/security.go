package security

import (
	"context"
	"os/exec"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	commandconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/command/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct{}

// Register registers security checks for the secret store helper command.
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "secrets.command", Title: "Secret store command", Run: command}}
}

// command checks the helper executable and any referenced script files for unsafe permissions, because it runs as the user on startup to load profile secrets.
func command(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	line := strings.TrimSpace(cfg.GetString(commandconfig.Command))
	if !cfg.GetBool(commandconfig.Enabled) || line == "" {
		return nil, nil
	}
	words, err := strs.Shell(line)
	if err != nil || len(words) == 0 {
		return nil, nil
	}
	var paths []string
	if found, err := exec.LookPath(fsx.ExpandHome(words[0])); err == nil {
		paths = append(paths, found)
	}
	for _, word := range words[1:] {
		if path := fsx.ExpandHome(word); (strings.ContainsAny(word, `/\`) || strings.HasPrefix(word, "~")) && fsx.IsFile(path) {
			paths = append(paths, path)
		}
	}
	var out []security.Finding
	for _, path := range paths {
		found, err := security.Swappable(path, path+"/", "secret store command target "+path)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}
