package app

import (
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// deviceModes are the ways this computer can be offered to the agent of a server on another machine, in the order the picker lists them.
var deviceModes = []tui.Choice{
	{ID: client.DeviceOff, Title: "Off", Detail: "A remote agent cannot act on this computer, and its server learns nothing about it."},
	{ID: client.DeviceAsk, Title: "Ask every time", Detail: "Each action a remote agent wants to take on this computer waits for your answer."},
	{ID: client.DeviceAlways, Title: "Always allow", Detail: "A remote agent acts on this computer without asking. Its server's own approvals " +
		"still apply."},
}

// deviceScreen lets the user choose whether the agent of a server on another machine may act on this computer. The choice is kept on
// this computer only, so no server ever sets or widens it.
func deviceScreen(host *app.App) tui.Screen {
	return tui.Screen{
		ID:    "device",
		Group: tui.GroupApp,
		Order: 70,
		Title: "This computer",
		Short: "Let a remote agent act on this computer",
		Slash: []string{"device"},
		Usage: "[off | ask | always]",
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			control := host.Offered()
			if control == nil {
				return kit.WM.Toast("This window cannot offer its computer to a remote agent.", wm.Warn, wm.DefaultToastTTL)
			}
			switch mode := strings.ToLower(strings.TrimSpace(argument)); mode {
			case client.DeviceOff, client.DeviceAsk, client.DeviceAlways:
				return setDeviceMode(kit, control, mode)
			case "":
				intro := []string{"When this window is connected to a server on another machine, its agent can run commands and use files " +
					"on this computer only as you choose here."}
				return kit.PickFrom(nil, "This computer", intro, "choose", deviceModes, control.DeviceMode(), func(choice tui.Choice) tea.Cmd {
					return setDeviceMode(kit, control, choice.ID)
				})
			}
			return kit.WM.Toast("Choose off, ask or always for this computer.", wm.Warn, wm.DefaultToastTTL)
		},
		Values: func(_ *tui.Kit, _ string, words []string) []cards.Offer {
			if len(words) > 0 {
				return nil
			}
			return []cards.Offer{{Text: client.DeviceOff, Meta: "never"}, {Text: client.DeviceAsk, Meta: "ask every time"},
				{Text: client.DeviceAlways, Meta: "allow without asking"}}
		},
	}
}

// setDeviceMode switches how this computer is offered off the event loop, since telling the server is a round trip, and reports it.
func setDeviceMode(kit *tui.Kit, control app.DeviceControl, mode string) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		err := control.SetDeviceMode(mode)
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast("Could not change how this computer is offered: "+strings.TrimSuffix(err.Error(), ".")+".", wm.Error,
					wm.DefaultToastTTL)
			}
			said := map[string]string{client.DeviceOff: "A remote agent can no longer act on this computer.",
				client.DeviceAsk:    "A remote agent can act on this computer after you allow each action.",
				client.DeviceAlways: "A remote agent can act on this computer without asking."}[mode]
			return kit.WM.Toast(said, wm.Success, wm.DefaultToastTTL)
		}
	})
}
