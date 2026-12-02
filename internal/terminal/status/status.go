package status

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	terminal *terminal.Terminal
}

func Register(host *status.Status, tm *terminal.Terminal) {
	host.Register(report{terminal: tm})
}

// Where the agent's commands run: the place in the brief report; whether it is ready, what its own checks found, the folder commands start
// in and the sudo password in the full one; and what the machine of a place off this computer runs in the deep one
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	backend, err := r.terminal.Configured(cfg)
	if err != nil {
		return []status.Section{{Name: status.Tools, Rows: []status.Row{{Label: "Commands run", Value: "Nowhere", Mark: status.Bad,
			Notes: []string{strs.Full(err.Error())}}}}}
	}
	place := status.Row{Label: "Commands run", Value: strs.Filled(backend.Where, backend.Title), Mark: status.Good}
	if err := r.terminal.Check(cfg); err != nil {
		place.Mark = status.Bad
		place.Notes = append(place.Notes, strs.Full(err.Error()))
	}
	if ask.Depth == status.Brief {
		return []status.Section{{Name: status.Tools, Rows: []status.Row{place}}}
	}
	place.Value = backend.Title + ", " + place.Value
	if variable := r.terminal.Holder(cfg); variable != "" {
		place.Notes = append(place.Notes, "Chosen by "+variable+" in the environment, over the setting.")
	}
	switch {
	case backend.Isolated:
		place.Notes = append(place.Notes, "Kept away from this computer, so risky commands run without asking.")
	case backend.Exposed != nil && backend.Exposed(cfg):
		place.Notes = append(place.Notes, "Its settings hand it folders of this computer, so risky commands ask first.")
	}
	if backend.Doctor != nil {
		checks, err := backend.Doctor(cfg, "", true)
		if err != nil {
			place.Rows = append(place.Rows, status.Row{Label: "Checks", Value: "Can't be read", Mark: status.Bad,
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
			place.Rows = append(place.Rows, status.Row{Label: "Its machine", Value: machine})
		} else {
			place.Rows = append(place.Rows, status.Row{Label: "Its machine", Value: "Did not answer", Mark: status.Bad})
		}
	}
	rows := []status.Row{place}
	start := status.Row{Label: "Commands start in", Value: "The folder of the session"}
	if folder := strings.TrimSpace(cfg.GetString(terminalconfig.Cwd)); folder != "" && !terminal.Placeholder(folder) {
		start.Value = folder
	}
	rows = append(rows, start)
	sudo := status.Row{Label: "Sudo password", Value: "None", Mark: status.Off}
	// The password the commands are given, from the environment or kept in the settings, as the terminal reads it
	if password := cfg.GetString(terminalconfig.SudoPassword); password != "" {
		where := "Kept in the settings"
		if cfg.Getenv("SUDO_PASSWORD") == password {
			where = "in SUDO_PASSWORD"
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
		item := status.Row{Label: strs.Clip(strs.Line(job.Command), 80), Value: "Process " + strconv.Itoa(job.Pid)}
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
