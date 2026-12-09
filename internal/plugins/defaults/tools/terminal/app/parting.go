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

// leftover lists the background processes that the window leaves running in its profile when it quits, for the summary that the app prints
// on quit. It has no screens
type leftover struct {
	processes terminalv1connect.ProcessServiceClient
}

func (l *leftover) Screens(conn *connect.Client) []tui.Screen {
	l.processes = terminalv1connect.NewProcessServiceClient(conn)
	return nil
}

// Parting returns the background processes still running when the window quits, by their commands, and their outcome: on the window's own
// server they end with icebath, and on another server they keep running and /processes shows them. It returns nothing when no process runs
// or the list can't be read.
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
	lines := []string{strs.Agreeing(len(running), "background process", "was", "were") + " still running as you quit:"}
	// Each command sits one nest step in under the line over them
	nest := strings.Repeat(" ", space.Lead)
	for _, command := range running {
		lines = append(lines, nest+command)
	}
	if own {
		return append(lines, "They end when icebath quits because they ran on its own server.")
	}
	return append(lines, "They keep running on the server. /processes in icebath shows them.")
}
