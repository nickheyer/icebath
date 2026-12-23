package security

import (
	"context"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/shellpath"
)

// probe is a missing file name, so Replaceable checks the folder that would hold it.
const probe = ".icebath-probe"

type checks struct {
	shells *shellpath.ShellPath
}

// Register adds the check on the folders icebath puts on PATH to host.
func Register(host *security.Security, sh *shellpath.ShellPath) {
	c := checks{shells: sh}
	host.Register(security.Checks{{Name: "shellpath.folders", Title: "Folders icebath put on PATH", Global: true, Run: c.folders}})
}

// folders finds the folders icebath puts on PATH that other accounts can change, directly or through a folder above them.
func (c checks) folders(ctx context.Context, _ *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, dir := range c.shells.Folders(ctx) {
		open, err := security.Replaceable(filepath.Join(dir, probe))
		if err != nil || open == "" {
			continue
		}
		finding := security.Finding{Key: dir, Severity: security.High, Title: "Other accounts can change a folder icebath put on PATH",
			About: "Other accounts can change " + open + ", which contains " + dir + ", a folder your shells search for programs. A " +
				"program another account puts there under the name icebath, or under any command name you run, runs as you.",
			Fix: "Let only you or the administrators write to " + open + "."}
		if security.Owned(open) {
			finding.Repairs = "Takes away write access to " + open + " from every other account."
			finding.Repair = func(context.Context) (string, error) {
				if err := security.Unwritable(open); err != nil {
					return "", err
				}
				return "Took away write access to " + open + " from every other account.", nil
			}
		}
		out = append(out, finding)
	}
	return out, nil
}
