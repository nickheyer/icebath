package app

import (
	"cmp"
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
)

// Reports running background processes when the terminal app exits
type leftover struct {
	processes terminalv1connect.ProcessServiceClient
}

func (l *leftover) Screens(conn *connect.Client) []tui.Screen {
	l.processes = terminalv1connect.NewProcessServiceClient(conn)
	return nil
}

// Returns summary lines for background processes still running at exit
func (l *leftover) Parting(ctx context.Context, own bool) []string {
	if l.processes == nil {
		return nil
	}
	response, err := l.processes.List(ctx, &terminalv1.ListRequest{})
	if err != nil {
		return nil
	}
	var running []string
	for _, p := range response.GetProcesses() {
		if p.GetStatus() != "exited" {
			running = append(running, cmp.Or(plain(p.GetCommand()), "Background process"))
		}
	}
	if len(running) == 0 {
		return nil
	}
	lines := []string{strs.Agreeing(len(running), "background process", "was", "were") + " still running when you quit:"}
	// Indent each command under the summary header
	nest := strings.Repeat(" ", space.Lead)
	for _, command := range running {
		lines = append(lines, nest+command)
	}
	if own {
		return append(lines, "They stop on exit because they ran on icebath's local server.")
	}
	return append(lines, "They continue running on the server; view them with /processes in icebath.")
}
