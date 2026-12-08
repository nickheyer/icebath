package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/shellpath"
)

type checks struct {
	shells *shellpath.ShellPath
}

// Registers the check of the icebath command: whether the shells of the user find it and run this program
func Register(host *doctor.Doctor, sh *shellpath.ShellPath) {
	host.Register(checks{shells: sh})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "install.command", Title: "icebath command", Area: doctor.AreaInstall, Order: 50, Run: c.command}}
}

// command checks that the icebath binary and launcher are healthy without nagging users to modify shell rc files.
func (c checks) command(ctx context.Context, _ *config.Config) ([]doctor.Finding, error) {
	report := c.shells.Report(ctx)
	var out []doctor.Finding
	var good string
	for _, it := range report.Items {
		if it.Group == shellpath.GroupShells || it.Group == shellpath.GroupCompletions {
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
		fix := it.Fix
		if it.Repairs && len(it.Files) > 0 {
			fix = "Use /path if you want to inspect or configure PATH settings manually."
		}
		text := strings.TrimSuffix(it.Detail, ".")
		if it.Title != "" && !strings.HasPrefix(strings.ToLower(text), strings.ToLower(it.Title)) {
			text = it.Title + ": " + text
		}
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: text, Detail: it.Value, Fix: fix, Key: it.Key})
	}
	if len(out) == 0 && good != "" {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strings.TrimSuffix(good, ".")})
	}
	return out, nil
}
