package status

import (
	"context"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// answerWait is the timeout for probing an already-running server at the configured address.
const answerWait = time.Second

type report struct {
	server *server.Server
	config *config.Config
}

func Register(host *status.Status, srv *server.Server, cfg *config.Config) {
	host.Register(report{server: srv, config: cfg})
}

// Sections builds the Server status section and, when applicable, container and process-reaping rows in the Computer section.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	address := r.config.GetString(serverconfig.Address)
	at, since := r.server.Serving()
	row := status.Row{Label: "Server", Mark: status.Good}
	hosted, tenure := r.server.Hosting(), r.server.Tenure()
	program := strconv.Itoa(os.Getpid())
	switch {
	case hosted != nil:
		row.Value = "Hosted by the program process " + program + " that embeds an icebath server at " + hosted.Address() + " for " +
			strs.Rounded(time.Since(hosted.Since()))
		row.Notes = []string{"No icebath server runs for this settings folder, so the other programs of this computer that use it attach " +
			"to this program and share its sessions: " + strs.Count(hosted.Attached(), "client") + " now. An icebath server that starts " +
			"for the folder takes it over."}
	case tenure != nil && tenure.Embedded:
		// The publication handed the folder over and still serves the clients that attached to it before.
		row.Value = "Handed over to the icebath server of this settings folder"
		row.Notes = []string{"The program process " + program + " keeps serving the " + strs.Count(tenure.Followers(), "client") +
			" that attached to it before, until it stops. New clients attach to that icebath server."}
	case at != "":
		row.Value = "Serving at " + at + " for " + strs.Rounded(time.Since(since))
		if r.server.Embedded() {
			row.Notes = []string{"It runs inside the program process " + program + ", which keeps this settings folder as an icebath " +
				"server does."}
		}
	case r.server.Embedded():
		row.Value = "Running inside the program process " + program + " for its own clients"
		row.Notes = []string{"It opens no port and no control channel, so no other program of this computer reaches it."}
	default:
		switch answers(ctx, r.config, address) {
		case ours:
			row.Value = "Running at " + address
			row.Notes = []string{"Running chat apps and schedules for all profiles in the background."}
		case theirs:
			row.Value, row.Mark = "Another icebath server, of another settings folder, is running at "+address, status.Warn
			row.Notes = []string{"It serves other profiles. Change " + serverconfig.Address + " to run both."}
		case stranger:
			row.Value, row.Mark = "Port in use by another program at "+address, status.Warn
			row.Notes = []string{"The server cannot bind this address. Change " + serverconfig.Address + "."}
		default:
			row.Value, row.Mark = "Not running", status.Off
			row.Notes = []string{"This server is not listening, so no client can reach it. Check " + serverconfig.Address + " and the " +
				"server logs."}
		}
	}
	// Report overall /healthz readiness. A server that listens nowhere is checked only when it runs inside a program, for that program's
	// own clients.
	health := r.server.Health(ctx)
	well := status.Row{Label: "Health", Value: "Healthy: serving and all required services are ready", Mark: status.Good}
	switch {
	case at == "" && !r.server.Embedded():
		well.Value, well.Mark = "Not checked: server is not listening", status.Off
	case len(health.Problems) > 0:
		well.Value, well.Mark = strs.Count(len(health.Problems), "service")+" unhealthy", status.Bad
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
	setting := status.Row{Label: "Address", Value: cast.ToString(r.config.Written(serverconfig.Address))}
	if r.server.Embedded() {
		setting.Notes = []string{"The program that runs this server decides where it listens. It uses this address only when it keeps " +
			"the folder as an icebath server does and names no other."}
	}
	rows := []status.Row{row, well, setting, r.password(at)}
	key := status.Row{Label: "API key", Value: "Not generated yet (created on first HTTP API request)", Mark: status.Off}
	if found := ask.Config.Getenv(serverconfig.APIKeyVariable); found != "" {
		key = status.Row{Label: "API key", Value: "in " + serverconfig.APIKeyVariable, Secret: found}
		if len(found) < serverconfig.APIKeyLength {
			key.Mark = status.Bad
			key.Notes = []string{"Key is too short, so HTTP API requests for " + ask.Config.Profile() + " are rejected."}
		}
	}
	rows = append(rows, key)
	rows = append(rows, limited(r.server.Limits())...)
	sections := []status.Section{{Name: status.Server, Rows: rows}}
	if computer := orphaned(r.server.Adopted()); len(computer) > 0 {
		sections = append(sections, status.Section{Name: status.Computer, Rows: computer})
	}
	return sections
}

// password says the server password: the password its listener accepts while the server listens at address, and with address empty the
// password the server takes when it starts. The row says which environment variable gives the password in place of a saved one, and
// keeps the password as its secret, which a report shows in part or as set.
func (r report) password(address string) status.Row {
	row := status.Row{Label: "Password"}
	given, taken := r.config.GetString(serverconfig.Token), r.server.Password()
	switch {
	case address != "" && taken == "":
		row.Value, row.Mark = "None, so only clients on this computer reach the server, with tickets", status.Off
		return row
	case address != "":
		row.Secret = taken
	case given != "":
		row.Secret = given
	default:
		row.Value, row.Mark = "Generated on first server start", status.Off
		return row
	}
	if _, setting, ok := r.config.Setting(serverconfig.Token); ok {
		if source, variable := r.config.Source(setting); source == config.FromEnvironment {
			row.Value = "in " + variable
			row.Notes = append(row.Notes, variable+" in the server's environment sets it, and it is never saved. Change or remove "+
				variable+" there, then start the server again.")
		}
	}
	if server.Weak(row.Secret) {
		row.Mark = status.Warn
		row.Notes = append(row.Notes, "It is easy to guess. /security show server.password says how to make it stronger.")
	}
	if address != "" && given != taken {
		row.Notes = append(row.Notes, "The password changed after the server started. The server takes the new one once it starts again.")
	}
	row.Notes = append(row.Notes, "/server shows the whole password and the link a client on another computer connects with.")
	return row
}

// limited formats OS open-file and glibc memory-arena status rows.
func limited(limits server.Limits) []status.Row {
	files := status.Row{Label: "Open files", Value: "Unlimited on this OS", Mark: status.Plain}
	if limits.Files >= 0 {
		files.Value = strs.Number(float64(limits.Files)) + " soft limit"
		if limits.FilesMost >= 0 && limits.FilesMost > limits.Files {
			files.Value += ", " + strs.Number(float64(limits.FilesMost)) + " hard limit"
		}
		if limits.FilesAsked > 0 {
			files.Mark = status.Good
			files.Notes = []string{strs.Number(float64(limits.FilesAsked)) + " requested by Open files."}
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
	arenas := status.Row{Label: "Memory arenas", Value: "glibc default", Mark: status.Off}
	if limits.Arenas > 0 {
		arenas.Value, arenas.Mark = strs.Count(limits.Arenas, "arena")+" max, set by "+limits.ArenasBy, status.Good
	}
	if limits.ArenasWhy != "" {
		arenas.Mark, arenas.Notes = status.Warn, []string{limits.ArenasWhy}
	}
	return append(rows, arenas)
}

// orphaned formats process-reaping status rows for the Computer section. adopted says whether the server made this process collect
// orphans: the reaping of a program that runs an icebath server in its own process is that program's, never the server's.
func orphaned(adopted bool) []status.Row {
	as, reaped := proc.Adopted()
	if !adopted {
		as = proc.Unadopted
	}
	count := strs.Count(int(reaped), "process") + " reaped"
	switch {
	case as == proc.First:
		return []status.Row{{Label: "First process", Value: "icebath (PID 1), reaps container orphans, " + count,
			Mark: status.Good}}
	case as == proc.Adopting && proc.Contained():
		return []status.Row{{Label: "Orphans", Value: "Reaped by icebath (subreaper under container PID 1), " + count,
			Mark: status.Good, Notes: []string{"Remaining child processes are terminated when icebath stops."}}}
	case as == proc.Adopting:
		return []status.Row{{Label: "Orphans", Value: "Reaped by icebath (subreaper), " + count, Mark: status.Good,
			Notes: []string{"Running child processes are left to the OS on shutdown so intentional background processes can outlive icebath."}}}
	case proc.Contained():
		if first := proc.Command(1); first != "" {
			return []status.Row{{Label: "First process", Value: first}}
		}
	}
	return nil
}

// answer classifies what is listening at the configured server address.
type answer int

const (
	nobody answer = iota
	ours
	theirs
	stranger
)

// answers probes address/livez without following redirects to identify whether it belongs to this icebath config directory.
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
	// Probe the exact address without redirects or keep-alive so another program redirecting to a real icebath server is not misclassified.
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
