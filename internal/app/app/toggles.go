package app

import (
	"cmp"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/pkg/display"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/toggle"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// App-wide switches for the mouse and the busy indicator. Each has a slash word that changes it, the same word alpha uses, and a setting
// every window follows at once
type switches struct {
	settings configv1connect.ConfigServiceClient
	// Mouse tracking from the setting, and whether the Termux layout gives the mouse to Termux, both from the last change
	mouse  string
	termux bool
}

// mouseSaid has the words a toast uses for each mouse tracking value, the same as the setting's option titles.
var mouseSaid = map[string]string{display.MouseAll: "all events", display.MouseClicks: "clicks and wheel", display.MouseOff: "off"}

func (s *switches) screens() []tui.Screen {
	return []tui.Screen{
		{
			ID:      "mouse",
			Group:   tui.GroupApp,
			Order:   82,
			Title:   "Mouse",
			Short:   "Change mouse tracking",
			Slash:   []string{"mouse"},
			Aliases: []string{"scroll"},
			Usage:   "[" + strings.Join(toggle.MouseWords, "|") + "]",
			Open:    s.turnMouse,
			Follows: map[string]func(*tui.Kit, string) tea.Cmd{
				appconfig.Tracking: func(kit *tui.Kit, value string) tea.Cmd {
					s.mouse = cmp.Or(scalar(value), display.MouseClicks)
					return s.track(kit)
				},
				appconfig.TermuxLayout: func(kit *tui.Kit, value string) tea.Cmd {
					s.termux = app.On(value)
					return s.track(kit)
				},
			},
		},
		{
			ID:    "indicator",
			Group: tui.GroupApp,
			Order: 84,
			Title: "Busy indicator",
			Short: "Change spinner symbols",
			Slash: []string{"indicator"},
			Usage: "[" + strings.Join(display.Indicators, "|") + "]",
			Open:  s.turnIndicator,
			Follows: map[string]func(*tui.Kit, string) tea.Cmd{
				appconfig.Indicator: func(kit *tui.Kit, value string) tea.Cmd { return kit.Indicate(scalar(value)) },
			},
		},
		// Events that send a desktop notification. The kit reads this setting in its single rule for things that deserve the user's attention
		{
			ID: "notifications",
			Follows: map[string]func(*tui.Kit, string) tea.Cmd{
				appconfig.Notify: func(kit *tui.Kit, value string) tea.Cmd {
					kit.Notifying(cmp.Or(scalar(value), display.NotifyAll))
					return nil
				},
			},
		},
	}
}

// Sets the mouse tracking in the terminal at once. Under Termux, tracking is off while the Termux layout gives the mouse to Termux
func (s *switches) track(kit *tui.Kit) tea.Cmd {
	mode := s.mouse
	if s.termux && proc.Termux() {
		mode = display.MouseOff
	}
	kit.WM.SetMouse(mode)
	return kit.WM.Wake()
}

// Handles /mouse: takes the tracking the word asks for, the same way alpha reads it, saves it for every window and reports it in one line
func (s *switches) turnMouse(kit *tui.Kit, argument string) tea.Cmd {
	next, ok := toggle.Mouse(argument, cmp.Or(s.mouse, display.MouseClicks))
	if !ok {
		return kit.WM.Toast(strings.TrimSpace(argument)+" is not a mouse mode. Give "+strs.Or(toggle.MouseWords)+".", wm.Warn,
			wm.DefaultToastTTL)
	}
	said := "Mouse tracking is set to " + mouseSaid[next] + "."
	if s.termux && proc.Termux() && next != display.MouseOff {
		said += " The Termux layout setting still leaves taps to Termux, so they open the keyboard."
	}
	return s.keep(kit, appconfig.Tracking, strconv.Quote(next), said)
}

// /indicator: the busy indicator by its name, or the next one with no word, saved for every window and said in one line
func (s *switches) turnIndicator(kit *tui.Kit, argument string) tea.Cmd {
	next, ok := toggle.Indicator(argument, cmp.Or(kit.Indicator(), display.IndicatorUnicode))
	if !ok {
		return kit.WM.Toast(strings.TrimSpace(argument)+" is not a busy indicator. Give "+strs.Or(display.Indicators)+".", wm.Warn,
			wm.DefaultToastTTL)
	}
	return s.keep(kit, appconfig.Indicator, strconv.Quote(next), "The busy indicator is "+next+".")
}

// Saves an app setting for every profile, makes every window follow it, and shows the result in a toast
func (s *switches) keep(kit *tui.Kit, key, value, said string) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		_, err := s.settings.Set(kit.Env.Ctx, &configv1.SetRequest{Key: key, Value: value})
		var now *configv1.GetResponse
		if err == nil {
			now, err = s.settings.Get(kit.Env.Ctx, &configv1.GetRequest{Key: key})
		}
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast("The change was not saved. "+strs.Full(lang.Reason(err)), wm.Error, wm.DefaultToastTTL)
			}
			return tea.Batch(kit.Changed(key, now.GetSetting().GetValue()), kit.WM.Toast(said, wm.Success, wm.DefaultToastTTL))
		}
	})
}
