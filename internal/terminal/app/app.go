// Package app draws the Sandbox page in the settings menu: the places where the agent's commands run, a page for each place with its checks
// and its options, setup for a place, the options for where commands run, and the key proxy. It also asks the user at the window for the
// sudo passwords that commands need.
package app

import (
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1/terminalv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	return []tui.Screen{sandboxScreen(terminalv1connect.NewBackendServiceClient(conn), configv1connect.NewConfigServiceClient(conn),
		terminalv1connect.NewSudoServiceClient(conn))}
}
