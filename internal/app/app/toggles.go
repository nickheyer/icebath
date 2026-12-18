package app

import (
	"cmp"
	"strconv"
	"strings"
	"sync"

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

// switches manages global mouse, busy-indicator, and notification settings across all windows.
type switches struct {
	settings configv1connect.ConfigServiceClient
	// Cached mouse tracking mode and Termux layout override.
	mouse  string
	termux bool
}

// mouseLabels maps mouse tracking modes to user-facing labels.
var mouseLabels = sync.OnceValue(func() map[string]string {
	return map[string]string{display.MouseAll: "all events", display.MouseClicks: "clicks and wheel", display.MouseOff: "off"}
})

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
		// Sync terminal desktop notification filtering.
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

// track applies the effective mouse tracking mode, disabling it in Termux when Termux layout is enabled.
func (s *switches) track(kit *tui.Kit) tea.Cmd {
	mode := s.mouse
	if s.termux && proc.Termux() {
		mode = display.MouseOff
	}
	kit.WM.SetMouse(mode)
	return kit.WM.Wake()
}

// turnMouse handles /mouse [mode], persisting and announcing the selected tracking mode.
func (s *switches) turnMouse(kit *tui.Kit, argument string) tea.Cmd {
	next, ok := toggle.Mouse(argument, cmp.Or(s.mouse, display.MouseClicks))
	if !ok {
		return kit.WM.Toast("Invalid mouse mode "+strings.TrimSpace(argument)+". Use "+strs.Or(toggle.MouseWords)+".", wm.Warn,
			wm.DefaultToastTTL)
	}
	msg := "Mouse tracking set to " + mouseLabels()[next] + "."
	if s.termux && proc.Termux() && next != display.MouseOff {
		msg += " Termux layout still passes taps to Termux so they open the keyboard."
	}
	return s.keep(kit, appconfig.Tracking, strconv.Quote(next), msg)
}

// turnIndicator handles /indicator [style], cycling or setting the spinner style globally.
func (s *switches) turnIndicator(kit *tui.Kit, argument string) tea.Cmd {
	next, ok := toggle.Indicator(argument, cmp.Or(kit.Indicator(), display.IndicatorUnicode))
	if !ok {
		return kit.WM.Toast("Invalid busy indicator "+strings.TrimSpace(argument)+". Use "+strs.Or(display.Indicators)+".", wm.Warn,
			wm.DefaultToastTTL)
	}
	return s.keep(kit, appconfig.Indicator, strconv.Quote(next), "Busy indicator set to "+next+".")
}

// keep persists a global setting, notifies all windows, and displays a toast.
func (s *switches) keep(kit *tui.Kit, key, value, msg string) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		_, err := s.settings.Set(kit.Env.Ctx, &configv1.SetRequest{Key: key, Value: value})
		var current *configv1.GetResponse
		if err == nil {
			current, err = s.settings.Get(kit.Env.Ctx, &configv1.GetRequest{Key: key})
		}
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast("Could not save change: "+strs.Full(lang.Reason(err)), wm.Error, wm.DefaultToastTTL)
			}
			return tea.Batch(kit.Changed(key, current.GetSetting().GetValue()), kit.WM.Toast(msg, wm.Success, wm.DefaultToastTTL))
		}
	})
}
