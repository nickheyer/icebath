package security

import (
	"context"
	"os/exec"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	commandconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/command/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct{}

// Whether others can change what prints the keys of a profile: the program and the scripts of the command the store runs
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "secrets.command", Title: "The command of the keys", Run: command}}
}

// The program the command runs, found on the search path when it names one bare, and every file its words name, each checked for others
// who could change it: what it prints becomes the keys of the profile, and it runs as the person whenever icebath starts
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
		found, err := security.Swappable(path, path+"/", "what the command of the keys runs, "+path)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}
