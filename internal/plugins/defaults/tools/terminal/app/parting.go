package app

import (
	"context"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"

	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Commands of the background processes the summary as the app quits names at most, the rest counted
const partingNamed = 5

// What the window leaves running of the background processes of its profile as it quits, which the summary as the app quits tells of; it
// brings no screens
type leftover struct {
	processes terminalv1connect.ProcessServiceClient
}

func (l *leftover) Screens(conn *connect.Client) []tui.Screen {
	l.processes = terminalv1connect.NewProcessServiceClient(conn)
	return nil
}

// The background processes still running as the window quits, by their commands, and what becomes of them: on the window's own server
// they end with icebath, on another they keep running and /processes shows them. Nothing when none runs or the list can't be read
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
			running = append(running, strs.Clip(strings.Join(strings.Fields(p.GetCommand()), " "), 60))
		}
	}
	if len(running) == 0 {
		return nil
	}
	lines := []string{strs.Agreeing(len(running), "background process", "was", "were") + " still running as you quit:"}
	for i, command := range running {
		if i == partingNamed {
			lines = append(lines, "  and "+strconv.Itoa(len(running)-partingNamed)+" more")
			break
		}
		lines = append(lines, "  "+command)
	}
	if own {
		return append(lines, "They end when icebath quits because they ran on its own server.")
	}
	return append(lines, "They keep running on the server. /processes in icebath shows them.")
}
