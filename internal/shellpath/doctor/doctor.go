package doctor

import (
	"context"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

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

// Whether the shells of the person find icebath and run this program, its command in its folder leads to it, the shell commands of the
// profiles are found and open profiles that are there, and no line icebath added puts a folder that is gone on PATH: one finding for each
// thing wrong, which setting up the shells repairs where it can
func (c checks) command(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	report := c.shells.Report(ctx)
	repair := func(ctx context.Context) (string, error) {
		lines, _, err := c.shells.SetUp(ctx)
		if err != nil {
			return "", err
		}
		var failed, done []string
		for _, line := range lines {
			if line.State == shellpath.Bad {
				failed = append(failed, strs.Sentence(line.Text))
				continue
			}
			done = append(done, strs.Sentence(line.Text))
		}
		if len(failed) > 0 {
			return "", errors.New(strings.Join(failed, " "))
		}
		return strings.Join(done, " "), nil
	}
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
		if it.Repairs {
			finding.Fix = strings.TrimSpace(it.Fix + " Repair sets the shells up, as /path setup does.")
			finding.Repair = repair
		}
		out = append(out, finding)
	}
	if len(out) == 0 && good != "" {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strings.TrimSuffix(good, ".")})
	}
	return out, nil
}
