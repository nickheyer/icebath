package security

import (
	"context"
	"path/filepath"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
)

// Name looked up in a folder that is no link, so Replaceable looks at the folder itself first
const probe = ".icebath-probe"

type checks struct {
	shells *shellpath.ShellPath
}

// Registers the check of the folders icebath puts on the person's PATH
func Register(host *security.Security, sh *shellpath.ShellPath) {
	c := checks{shells: sh}
	host.Register(security.Checks{{Name: "shellpath.folders", Title: "Folders icebath put on PATH", Global: true, Run: c.folders}})
}

// Whether others may change what is in a folder icebath put first on the person's PATH, so they could put a program of their own there
// under the name of icebath or of any command the person types, which then runs as the person
func (c checks) folders(context.Context, *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, dir := range c.shells.Folders() {
		open, err := security.Replaceable(filepath.Join(dir, probe))
		if err != nil || open == "" {
			continue
		}
		finding := security.Finding{Key: dir, Severity: security.High, Title: "Others can put programs in a folder icebath put on PATH",
			About: "Others may change what is in " + open + ", which holds " + dir + ", a folder your shells look in first: a program they put " +
				"there under the name of icebath, or of a command you type, runs as you.",
			Fix: "Let only you, or the administrators, change " + open + "."}
		if security.Owned(open) {
			finding.Repairs = "Takes the right to change what is in " + open + " away from everyone but you."
			finding.Repair = func(context.Context) (string, error) {
				if err := security.Unwritable(open); err != nil {
					return "", err
				}
				return "Only you may change what is in " + open + " now.", nil
			}
		}
		out = append(out, finding)
	}
	return out, nil
}
