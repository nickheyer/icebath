// Package app implements the Sandbox settings screen and sudo password prompt.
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
