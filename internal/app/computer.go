package app

import (
	"context"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// DeviceControl reads and changes whether this computer is offered to the agent of a server on another machine.
type DeviceControl interface {
	// DeviceMode returns off, ask or always.
	DeviceMode() string
	// SetDeviceMode switches the mode, keeps it on this computer and tells the server the window is connected to.
	SetDeviceMode(mode string) error
}

// Longest detail a consent card shows, in characters: the rest is summarized by its length.
const consentDetailMost = 20_000

// Offering hands the app the control of how this computer is offered to a remote agent.
func (a *App) Offering(control DeviceControl) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.computer = control
}

// Offered returns the control of how this computer is offered to a remote agent, or nil when the window has none.
func (a *App) Offered() DeviceControl {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.computer
}

// Consent shows the user one action the agent of a server on another machine wants to take on this computer and returns their answer:
// allow once, allow for this chat, or deny. Everything shown comes from the server, so it is cleaned of terminal escapes first. The card
// closes and the answer is deny when ctx ends, which happens when the server stops waiting, and when the app is not running.
func (a *App) Consent(ctx context.Context, ask client.DeviceConsent) client.DeviceDecision {
	a.mu.Lock()
	kit := a.kit
	a.mu.Unlock()
	if kit == nil {
		return client.DeviceDeny
	}
	line := func(text string) string { return strings.Join(strings.Fields(term.SanitizeDisplay(text)), " ") }
	detail := term.SanitizeDisplay(ask.Detail)
	if count := len([]rune(detail)); count > consentDetailMost {
		detail = string([]rune(detail)[:consentDetailMost]) + "\n[" + strs.Count(count-consentDetailMost, "more character") + " not shown]"
	}
	intro := []string{line(ask.Summary), "Asked for chat " + line(ask.Session) + " in profile " + line(ask.Profile) + " with the " +
		line(ask.Tool) + " tool."}
	choices := []tui.Choice{
		{ID: "once", Title: "Allow once", Detail: detail},
		{ID: "session", Title: "Allow for this chat", Detail: detail},
		{ID: "deny", Title: "Deny", Detail: detail},
	}
	answer := make(chan client.DeviceDecision, 1)
	var shown wm.Card
	kit.Apply(func() tea.Cmd {
		if ctx.Err() != nil {
			return nil
		}
		cmd := kit.PickFrom(nil, "Act on this computer?", intro, "answer", choices, "deny", func(choice tui.Choice) tea.Cmd {
			decision := client.DeviceDeny
			switch choice.ID {
			case "once":
				decision = client.DeviceAllowOnce
			case "session":
				decision = client.DeviceAllowSession
			}
			select {
			case answer <- decision:
			default:
			}
			return nil
		})
		shown = kit.WM.Overlay()
		return cmd
	})
	select {
	case decision := <-answer:
		return decision
	case <-ctx.Done():
		// The server stopped waiting: the card goes away without an answer.
		kit.Apply(func() tea.Cmd {
			if shown != nil && kit.WM.ShowsOverlay(shown) {
				return kit.WM.DismissCard(shown)
			}
			return nil
		})
		return client.DeviceDeny
	}
}
