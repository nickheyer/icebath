package status

import (
	"context"
	"net"
	"net/http"
	"time"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a look at whether something answers at the address of the server waits
const answerWait = time.Second

type report struct {
	server *server.Server
	config *config.Config
}

func Register(host *status.Status, srv *server.Server, cfg *config.Config) {
	host.Register(report{server: srv, config: cfg})
}

// The server: whether this process serves and where, since when, or whether another answers at its address, and whether it is well; in
// the full report its password, the key of the HTTP API of the profile, and among the rows of this computer what becomes of the processes
// orphaned below it
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	address := r.config.GetString(serverconfig.Address)
	at, since := r.server.Serving()
	row := status.Row{Label: "Server", Mark: status.Good}
	switch {
	case at != "":
		row.Value = "Serving at " + at + " for " + strs.Rounded(time.Since(since))
	default:
		switch answers(ctx, r.config, address) {
		case ours:
			row.Value = "Running at " + address
			row.Notes = []string{"The server runs chat apps and schedules for every profile without an open terminal."}
		case theirs:
			row.Value, row.Mark = "A server for another settings folder runs at "+address, status.Warn
			row.Notes = []string{"It serves other profiles. Set another address in /server to run both."}
		case stranger:
			row.Value, row.Mark = "Another program uses "+address, status.Warn
			row.Notes = []string{"The server can't start there. Change the address in /server."}
		default:
			row.Value, row.Mark = "Not running", status.Off
			row.Notes = []string{"A profile's chat apps and schedules run only while a terminal has it open."}
		}
	}
	// Whether this icebath is well, as the health check of a container asks it at /healthz: it serves and every service it wants up is
	// up and ready
	health := r.server.Health(ctx)
	well := status.Row{Label: "Health", Value: "Well: it serves and every service it wants up is up and ready", Mark: status.Good}
	switch {
	case at == "":
		well.Value, well.Mark = "Not checked: this process has no server address", status.Off
	case !health.Well():
		well.Value, well.Mark = strs.Count(len(health.Problems), "service")+" not well", status.Bad
		for _, problem := range health.Problems {
			well.Notes = append(well.Notes, problem.Title+": "+problem.Why)
		}
	}
	if ask.Depth == status.Brief {
		rows := []status.Row{row}
		if well.Mark == status.Bad {
			rows = append(rows, well)
		}
		return []status.Section{{Name: status.Server, Rows: rows}}
	}
	rows := []status.Row{row, well, {Label: "Address", Value: cast.ToString(r.config.Written(serverconfig.Address))}}
	password := status.Row{Label: "Password", Value: "Made the first time the server starts", Mark: status.Off}
	if token := r.config.GetString(serverconfig.Token); token != "" {
		password = status.Row{Label: "Password", Secret: token, Notes: []string{"Shown whole, with the link apps connect with, in /server."}}
	}
	rows = append(rows, password)
	key := status.Row{Label: "API key", Value: "None yet: the server makes one as the HTTP API is first asked", Mark: status.Off}
	if found := ask.Config.Getenv(serverconfig.APIKeyVariable); found != "" {
		key = status.Row{Label: "API key", Value: "in " + serverconfig.APIKeyVariable, Secret: found}
		if len(found) < serverconfig.APIKeyLength {
			key.Mark = status.Bad
			key.Notes = []string{"It is too short, so the HTTP API answers nobody for " + ask.Config.Profile() + "."}
		}
	}
	rows = append(rows, key)
	rows = append(rows, limited(r.server.Limits())...)
	sections := []status.Section{{Name: status.Server, Rows: rows}}
	if computer := orphaned(); len(computer) > 0 {
		sections = append(sections, status.Section{Name: status.Computer, Rows: computer})
	}
	return sections
}

// What the system lets this process have of what Open files and Memory arenas ask: the files it may hold open at once and the arenas of
// the allocator of glibc, where the process holds it
func limited(limits server.Limits) []status.Row {
	files := status.Row{Label: "Open files", Value: "No bound on this system", Mark: status.Plain}
	if limits.Files >= 0 {
		files.Value = strs.Number(float64(limits.Files)) + " at once"
		if limits.FilesMost >= 0 && limits.FilesMost > limits.Files {
			files.Value += ", " + strs.Number(float64(limits.FilesMost)) + " at most"
		}
		if limits.FilesAsked > 0 {
			files.Mark = status.Good
			files.Notes = []string{strs.Number(float64(limits.FilesAsked)) + " asked by Open files."}
		}
	}
	if limits.FilesWhy != "" {
		files.Mark = status.Warn
		files.Notes = append(files.Notes, limits.FilesWhy)
	}
	rows := []status.Row{files}
	if !limits.Glibc {
		return rows
	}
	arenas := status.Row{Label: "Memory arenas", Value: "As glibc decides", Mark: status.Off}
	if limits.Arenas > 0 {
		arenas.Value, arenas.Mark = strs.Count(limits.Arenas, "arena")+" at most, by "+limits.ArenasBy, status.Good
	}
	if limits.ArenasWhy != "" {
		arenas.Mark, arenas.Notes = status.Warn, []string{limits.ArenasWhy}
	}
	return append(rows, arenas)
}

// What becomes of the processes orphaned below this one, among the rows of this computer: the first process of its container reaps every
// one, a server below the container's init or outside a container those below it. In a container that leaves them to its first process,
// which program that is
func orphaned() []status.Row {
	as, reaped := proc.Adopted()
	count := strs.Count(int(reaped), "process") + " reaped so far"
	switch {
	case as == proc.First:
		return []status.Row{{Label: "First process", Value: "icebath, which reaps every process orphaned in the container, " + count,
			Mark: status.Good}}
	case as == proc.Adopting && proc.Contained():
		return []status.Row{{Label: "Orphans", Value: "Reaped by icebath below the container's PID 1, " + count,
			Mark: status.Good, Notes: []string{"The processes left below icebath as it stops are ended with it."}}}
	case as == proc.Adopting:
		return []status.Row{{Label: "Orphans", Value: "Reaped by icebath, " + count, Mark: status.Good,
			Notes: []string{"Processes still running below icebath when it stops are left to the system, since they may be meant to " +
				"outlive it."}}}
	case proc.Contained():
		if first := proc.Command(1); first != "" {
			return []status.Row{{Label: "First process", Value: first}}
		}
	}
	return nil
}

// What answers at the address: nothing, an icebath server of this settings folder, an icebath server of another folder, or another program
type answer int

const (
	nobody answer = iota
	ours
	theirs
	stranger
)

// What answers at the address, asked on its route of health, which names the settings folder the server serves
func answers(ctx context.Context, cfg *config.Config, address string) answer {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nobody
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	ctx, cancel := context.WithTimeout(ctx, answerWait)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+server.LivePath, nil)
	if err != nil {
		return nobody
	}
	// The probe asks this one address and follows no redirect. An icebath server answers its health route itself, so a redirect is the
	// answer of another program, and following it would take a server at another address for the one here. The connection closes with
	// the answer, so nothing of the probe stays open after it
	client := &http.Client{
		Transport:     &http.Transport{DialContext: httpx.Dialing(&net.Dialer{Timeout: answerWait}), DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	response, err := client.Do(request)
	if err != nil {
		return nobody
	}
	response.Body.Close()
	switch folder := response.Header.Get(server.FolderHeader); {
	case folder == "" || response.StatusCode >= http.StatusMultipleChoices && response.StatusCode < http.StatusBadRequest:
		return stranger
	case folder == server.Folder(cfg.Dir()):
		return ours
	}
	return theirs
}
