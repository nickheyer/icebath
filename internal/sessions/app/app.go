// Package app adds the Session storage, search and insights screens and /autoprune to the terminal app. /autoprune with no argument
// opens Session storage, on and off turn automatic session pruning at server start on or off, and later postpones the low disk question for
// a week
package app

import (
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	settings := configv1connect.NewConfigServiceClient(conn)
	service := sessionsv1connect.NewSessionServiceClient(conn)
	return []tui.Screen{storageScreen(service, settings), searchScreen(service, toolsv1connect.NewToolServiceClient(conn)), insightsScreen(service), {
		ID:    "autoprune",
		Short: "Delete old sessions when the server starts",
		Slash: []string{"autoprune"},
		Usage: "[on|off|later|status]",
		Open:  func(kit *tui.Kit, argument string) tea.Cmd { return autoprune(kit, settings, argument) },
	}}
}

func autoprune(kit *tui.Kit, settings configv1connect.ConfigServiceClient, argument string) tea.Cmd {
	switch answer := sessions.PruneWord(argument); answer {
	case sessions.PruneStatus:
		return kit.Open(configapp.Settings, sessionsconfig.Key)
	case sessions.PruneOn, sessions.PruneOff:
		return keep(kit, settings, sessionsconfig.AutoPrune, strconv.FormatBool(answer == sessions.PruneOn), "")
	case sessions.PruneLater:
		return keep(kit, settings, sessionsconfig.PruneAsk, strconv.Quote(sessions.Later(time.Now())), "icebath asks again in a week if the disk is still low.")
	}
	return kit.WM.Toast(strings.TrimSpace(argument)+" is not an option for /autoprune. Give on, off, later or status.", wm.Warn, wm.DefaultToastTTL)
}

// keep saves a setting like its row in Settings does and shows the message that the row shows, or the told text when it is not empty
func keep(kit *tui.Kit, settings configv1connect.ConfigServiceClient, key, value, told string) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		_, err := settings.Set(kit.Env.Ctx, &configv1.SetRequest{Key: key, Value: value})
		var now *configv1.Setting
		if err == nil && told == "" {
			var response *configv1.GetResponse
			if response, err = settings.Get(kit.Env.Ctx, &configv1.GetRequest{Key: key}); err == nil {
				now = response.GetSetting()
				told = now.GetTitle() + " is now " + now.GetShown() + "."
				if now.GetApply() == configv1.Apply_APPLY_RESTART {
					told = now.GetTitle() + " is now " + now.GetShown() + ", effective after icebath restarts."
				}
			}
		}
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast("Could not save the change: "+strings.TrimSuffix(lang.Reason(err), ".")+".", wm.Error, wm.DefaultToastTTL)
			}
			if now != nil {
				return tea.Batch(kit.Changed(key, now.GetValue()), kit.WM.Toast(told, wm.Success, wm.DefaultToastTTL))
			}
			return kit.WM.Toast(told, wm.Success, wm.DefaultToastTTL)
		}
	})
}
