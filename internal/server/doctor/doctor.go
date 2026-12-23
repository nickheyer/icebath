package doctor

import (
	"context"
	"strconv"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	server *server.Server
}

// Register adds server diagnostics for container process reaping and OS resource limits.
func Register(host *doctor.Doctor, srv *server.Server) {
	host.Register(checks{server: srv})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "server.orphans", Title: "Exited processes", Area: doctor.AreaSystem, Order: 40, Run: orphans},
		{Name: "server.limits", Title: "Open files and memory arenas", Area: doctor.AreaSystem, Order: 41, Run: c.limits},
	}
}

// orphans checks whether exited container processes are reaped by icebath or the container PID 1.
func orphans(context.Context, *config.Config) ([]doctor.Finding, error) {
	if !proc.Contained() {
		return nil, nil
	}
	as, reaped := proc.Adopted()
	switch as {
	case proc.First:
		return []doctor.Finding{{Status: doctor.Good, Text: "icebath is PID 1 in this container and reaps all exited processes",
			Detail: strs.Count(int(reaped), "process") + " reaped"}}, nil
	case proc.Adopting:
		return []doctor.Finding{{Status: doctor.Good, Text: "icebath reaps orphaned descendant processes",
			Detail: strs.Count(int(reaped), "process") + " reaped"}}, nil
	}
	waiting := proc.Unreaped(1)
	if waiting == 0 {
		return nil, nil
	}
	detail := strs.Count(waiting, "process")
	if first := proc.Command(1); first != "" {
		detail += ", PID 1 is " + first
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Exited processes are waiting for the container PID 1 to reap them",
		Detail: detail, Key: "unreaped",
		Fix: "Start the container with icebath server as PID 1, or enable an init process such as " +
			"docker run --init. Unreaped processes occupy process table slots until the container exits."}}, nil
}

// limits checks whether the startup open-file and glibc memory-arena limits were applied.
func (c checks) limits(context.Context, *config.Config) ([]doctor.Finding, error) {
	limits := c.server.Limits()
	var findings []doctor.Finding
	switch {
	case limits.FilesWhy != "":
		asked := strconv.FormatInt(limits.FilesAsked, 10)
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "Open-file limit is lower than the Open files setting",
			Detail: limits.FilesWhy, Key: "files",
			Fix: "Raise the user limit with ulimit -n " + asked + ", LimitNOFILE=" + asked +
				" in the service unit, or /etc/security/limits.conf, then restart icebath. Alternatively, lower Open files in " +
				"/settings."})
	case limits.FilesAsked > 0 && limits.Files >= 0:
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: "Open-file limit meets the Open files setting",
			Detail: strs.Number(float64(limits.Files)) + " max"})
	}
	switch {
	case limits.ArenasWhy != "":
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "glibc memory arenas could not be capped as configured",
			Detail: limits.ArenasWhy, Key: "arenas",
			Fix: "Set MALLOC_ARENA_MAX to a positive integer such as 4, or unset it to use Memory arenas in /settings, then restart " +
				"icebath."})
	case limits.Arenas > 0:
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: "glibc memory arenas are capped",
			Detail: strs.Count(limits.Arenas, "arena") + ", set by " + limits.ArenasBy})
	}
	return findings, nil
}
