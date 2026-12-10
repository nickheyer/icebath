package security

import (
	"context"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
)

// probe is a nonexistent filename used to check write permissions on the parent directory itself.
const probe = ".icebath-probe"

type checks struct {
	shells *shellpath.ShellPath
}

// Register registers security checks for directories icebath added to PATH.
func Register(host *security.Security, sh *shellpath.ShellPath) {
	c := checks{shells: sh}
	host.Register(security.Checks{{Name: "shellpath.folders", Title: "Directories icebath added to PATH", Global: true, Run: c.folders}})
}

// folders checks whether directories added to PATH can be modified by other users.
func (c checks) folders(context.Context, *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, dir := range c.shells.Folders() {
		open, err := security.Replaceable(filepath.Join(dir, probe))
		if err != nil || open == "" {
			continue
		}
		finding := security.Finding{Key: dir, Severity: security.High, Title: "Other users can modify a directory icebath added to PATH",
			About: "Other users can modify " + open + ", which contains " + dir + ", a directory searched first by your shells. " +
				"Programs placed there named icebath or matching any command you run will execute as you.",
			Fix: "Restrict write permissions on " + open + " to you or administrators."}
		if security.Owned(open) {
			finding.Repairs = "Removes write permissions on " + open + " for everyone except you."
			finding.Repair = func(context.Context) (string, error) {
				if err := security.Unwritable(open); err != nil {
					return "", err
				}
				return "Restricted write permissions on " + open + " to you.", nil
			}
		}
		out = append(out, finding)
	}
	return out, nil
}
