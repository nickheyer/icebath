package doctor

import (
	"context"
	"strconv"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	server *server.Server
}

// Whether the processes that end in the container icebath runs in are reaped, and whether the system let icebath have the open files and
// the memory arenas its settings ask
func Register(host *doctor.Doctor, srv *server.Server) {
	host.Register(checks{server: srv})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "server.orphans", Title: "Processes that ended", Area: doctor.AreaSystem, Order: 40, Run: orphans},
		{Name: "server.limits", Title: "Open files and memory arenas", Area: doctor.AreaSystem, Order: 41, Run: c.limits},
	}
}

// Whether the processes that end in the container this icebath runs in are reaped: by icebath as its first process or as the reaper of its
// descendants, else by the first process of the container, which a shell or a program that is no init never does
func orphans(context.Context, *config.Config) ([]doctor.Finding, error) {
	if !proc.Contained() {
		return nil, nil
	}
	as, reaped := proc.Adopted()
	switch as {
	case proc.First:
		return []doctor.Finding{{Status: doctor.Good, Text: "icebath is the first process of its container and reaps every process that ends in it",
			Detail: strs.Count(int(reaped), "process") + " reaped"}}, nil
	case proc.Adopting:
		return []doctor.Finding{{Status: doctor.Good, Text: "icebath reaps the processes that end below it",
			Detail: strs.Count(int(reaped), "process") + " reaped"}}, nil
	}
	waiting := proc.Unreaped(1)
	if waiting == 0 {
		return nil, nil
	}
	detail := strs.Count(waiting, "process")
	if first := proc.Command(1); first != "" {
		detail += ", first process " + first
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Processes that ended wait for the first process of the container to reap them",
		Detail: detail, Key: "unreaped",
		Fix: "Start the container with icebath server as its first process, as the image of icebath does, or with an init such as " +
			"docker run --init. Each process that is never reaped holds a place in the table of processes until the container stops."}}, nil
}

// Whether the system let this process hold open the files Open files asks for, and capped the arenas of the allocator of glibc as Memory
// arenas or MALLOC_ARENA_MAX ask; what each came to otherwise. Nothing to say where neither asks anything this system bounds
func (c checks) limits(context.Context, *config.Config) ([]doctor.Finding, error) {
	limits := c.server.Limits()
	var findings []doctor.Finding
	switch {
	case limits.FilesWhy != "":
		asked := strconv.FormatInt(limits.FilesAsked, 10)
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "icebath may hold fewer files open than Open files asks for",
			Detail: limits.FilesWhy, Key: "files",
			Fix: "Raise the limit of this user, such as with ulimit -n " + asked + " in the shell icebath starts from, LimitNOFILE=" + asked +
				" in the service that runs it or a line in /etc/security/limits.conf, then start icebath again. Or lower Open files in " +
				"/settings."})
	case limits.FilesAsked > 0 && limits.Files >= 0:
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: "icebath may hold open the files Open files asks for",
			Detail: strs.Number(float64(limits.Files)) + " at once"})
	}
	switch {
	case limits.ArenasWhy != "":
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: "The memory arenas of glibc are not capped as asked",
			Detail: limits.ArenasWhy, Key: "arenas",
			Fix: "Set MALLOC_ARENA_MAX to a whole number such as 4, or take it out to have Memory arenas in /settings decide, then start " +
				"icebath again."})
	case limits.Arenas > 0:
		findings = append(findings, doctor.Finding{Status: doctor.Good, Text: "The memory arenas of glibc are capped",
			Detail: strs.Count(limits.Arenas, "arena") + ", by " + limits.ArenasBy})
	}
	return findings, nil
}
