package status

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	terminal *terminal.Terminal
}

func Register(host *status.Status, tm *terminal.Terminal) {
	host.Register(report{terminal: tm})
}

// Sections reports the configured command environment, working folder, sudo password status, and running background processes.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	backend, err := r.terminal.Configured(cfg)
	if err != nil {
		return []status.Section{{Name: status.Tools, Rows: []status.Row{{Label: "Command environment", Value: "Unavailable", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	place := status.Row{Label: "Command environment", Value: strs.Filled(backend.Where, backend.Title), Mark: status.Good}
	if err := r.terminal.Check(cfg); err != nil {
		place.Mark = status.Bad
		place.Notes = append(place.Notes, strs.Full(err.Error()))
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Tools, Rows: []status.Row{place}}}
	}
	place.Value = backend.Title + ", " + place.Value
	if variable := r.terminal.Holder(cfg); variable != "" {
		place.Notes = append(place.Notes, "Overridden by environment variable "+variable+".")
	}
	switch {
	case backend.Isolated:
		place.Notes = append(place.Notes, "Isolated from this machine, so risky commands run without confirmation.")
	case backend.Exposed != nil && backend.Exposed(cfg):
		place.Notes = append(place.Notes, "Mounts local folders, so risky commands require confirmation.")
	}
	if backend.Doctor != nil {
		checks, err := backend.Doctor(cfg, "", true)
		if err != nil {
			place.Rows = append(place.Rows, status.Row{Label: "Checks", Value: "Unavailable", Mark: status.Bad,
				Notes: []string{strs.Full(err.Error())}})
		}
		for _, check := range checks {
			row := status.Row{Label: check.Label, Value: check.State, Mark: status.Good}
			if !check.OK {
				row.Mark = status.Bad
			}
			if check.Detail != "" {
				row.Notes = append(row.Notes, strs.Full(check.Detail))
			}
			if check.Fix != "" && !check.OK {
				row.Notes = append(row.Notes, strs.Full(check.Fix))
			}
			place.Rows = append(place.Rows, row)
		}
	}
	if ask.Depth == status.Deep && backend.Remote {
		if machine := strings.TrimSpace(r.terminal.Probe(ctx, cfg, backend)); machine != "" {
			place.Rows = append(place.Rows, status.Row{Label: "Host", Value: machine})
		} else {
			place.Rows = append(place.Rows, status.Row{Label: "Host", Value: "No response", Mark: status.Bad})
		}
	}
	rows := []status.Row{place}
	start := status.Row{Label: "Working folder", Value: "Session folder"}
	if folder := strings.TrimSpace(cfg.GetString(terminalconfig.Cwd)); folder != "" {
		start.Value = folder
	}
	rows = append(rows, start)
	sudo := status.Row{Label: "Sudo password", Mark: status.Off}
	// Read the sudo password from environment or settings as configured.
	if password := cfg.GetString(terminalconfig.SudoPassword); password != "" {
		where := "Configured in settings"
		if cfg.Getenv("SUDO_PASSWORD") == password {
			where = "Set via SUDO_PASSWORD"
		}
		sudo = status.Row{Label: "Sudo password", Value: where, Secret: password}
	}
	rows = append(rows, sudo)
	processes := status.Row{Label: "Background processes", Value: "None running"}
	running := 0
	for _, job := range r.terminal.Jobs.List(cfg, "", false) {
		if job.Status != "running" {
			continue
		}
		running++
		item := status.Row{Label: strs.Line(job.Command), Value: "PID " + strconv.Itoa(job.Pid)}
		if job.Uptime != nil {
			item.Value += ", running for " + strs.Rounded(time.Duration(*job.Uptime)*time.Second)
		}
		processes.Rows = append(processes.Rows, item)
	}
	if running > 0 {
		processes.Value = strs.Count(running, "process") + " running"
	}
	rows = append(rows, processes)
	return []status.Section{{Name: status.Tools, Rows: rows}}
}
