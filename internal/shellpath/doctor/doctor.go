package doctor

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/shellpath"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// fix is the way to fix a finding that setting up the shell path repairs.
const fix = "Run /path setup --yes, or repair this finding."

type checks struct {
	shells *shellpath.ShellPath
}

// Register adds the check of how shells find the icebath program and the profile launchers to host.
func Register(host *doctor.Doctor, sh *shellpath.ShellPath) {
	host.Register(checks{shells: sh})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "install.command", Title: "icebath on PATH", Area: doctor.AreaInstall, Order: 50, Run: c.command}}
}

// command checks that shells find the icebath program and the profile launchers. It leaves each shell's startup files to /path: a
// shell that does not find icebath shows in the On PATH finding already.
func (c checks) command(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	report := c.shells.Report(ctx)
	var out []doctor.Finding
	var good string
	for _, it := range report.Items {
		if it.Group == shellpath.GroupShells {
			continue
		}
		switch it.State {
		case shellpath.Good:
			if it.Key == "found" {
				good = it.Detail
			}
			continue
		case shellpath.Note:
			continue
		}
		text := strings.TrimSuffix(it.Detail, ".")
		if it.Title != "" && !strings.HasPrefix(strings.ToLower(text), strings.ToLower(it.Title)) {
			text = it.Title + ": " + strs.Lower(text)
		}
		finding := doctor.Finding{Status: doctor.Warn, Text: text, Detail: it.Value, Fix: it.Fix, Key: it.Key}
		if it.Repairs && len(it.Files) > 0 {
			files := it.Files
			finding.Fix = fix
			finding.Repair = func(ctx context.Context) (string, error) { return c.repair(ctx, files) }
		}
		out = append(out, finding)
	}
	if len(out) == 0 && good != "" {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strings.TrimSuffix(good, ".")})
	}
	return out, nil
}

// repair sets the shell path up for files and says what it did. A failed step fails the repair, and the error says every step.
func (c checks) repair(ctx context.Context, files []string) (string, error) {
	lines, _, err := c.shells.SetUp(ctx, files)
	if err != nil {
		return "", err
	}
	var done []string
	failed := false
	for _, line := range lines {
		done = append(done, line.Text)
		if line.State == shellpath.Bad || line.State == shellpath.Warn {
			failed = true
		}
	}
	if failed {
		return "", errors.New(strings.Join(done, " "))
	}
	return strings.Join(done, " "), nil
}
