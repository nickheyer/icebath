package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// tildes returns the files with the home folder written ~.
func tildes(files []string) []string {
	out := make([]string, len(files))
	for i, file := range files {
		out[i] = fsx.Tilde(file)
	}
	return out
}

type checks struct {
	shells *shellpath.ShellPath
}

// Registers the check of the icebath command: whether the shells of the person find it and run this program
func Register(host *doctor.Doctor, sh *shellpath.ShellPath) {
	host.Register(checks{shells: sh})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "install.command", Title: "icebath command", Area: doctor.AreaInstall, Order: 50, Run: c.command}}
}

// command checks that the shells find icebath and run this program, with one finding for each fault.
// It has no repair, as only /path shows each file before it changes one.
func (c checks) command(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	report := c.shells.Report(ctx)
	var out []doctor.Finding
	var good string
	for _, it := range report.Items {
		switch it.State {
		case shellpath.Good:
			if it.Key == "found" {
				good = it.Detail
			}
			continue
		case shellpath.Note:
			continue
		}
		finding := doctor.Finding{Status: doctor.Warn, Text: strings.TrimSuffix(it.Detail, "."), Detail: it.Value, Fix: it.Fix, Key: it.Key}
		if it.Repairs && len(it.Files) > 0 {
			finding.Fix = "Type /path to see each change to " + strs.And(tildes(it.Files)) + " and make it."
		}
		out = append(out, finding)
	}
	if len(out) == 0 && good != "" {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strings.TrimSuffix(good, ".")})
	}
	return out, nil
}
