// The screen of the curator: running it or a preview of it on a page that shows each step and stopping it, its runs and what each did with
// undoing one, the skills it tends, the change log of the skills, cleaning up by hand and its options
package app

import (
	"connectrpc.com/connect/v2"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	curatorconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/curator/v1/curatorv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
)

// Screen of the curator
const Screen = "curator"

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := curatorv1connect.NewCuratorServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupAbilities,
		Order: 61,
		Title: "Curator",
		Short: "Tidy up the skills the agent wrote",
		Slash: []string{"curator"},
		Usage: "[@profile] [run|preview|stop|pause|resume|skills|runs|changes|snapshots|archive|delete|<skill>|<pin|unpin|lock|unlock|adopt|archive|restore> <skill>]",
		Area:  curatorconfig.Key,
		Pages: func(kit *tui.Kit, name string) []tui.Page { return curatorPages(kit, service, name) },
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, target := profile.Split(argument)
			return (&page{kit: kit, service: service, settings: settings, profile: name}).open(target)
		},
	}}
}
