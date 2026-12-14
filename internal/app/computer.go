package app

import (
	"context"
	"sync"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/harness"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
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

// consentGate returns the one-slot turn consent prompts take, so concurrent prompts wait for one another instead of replacing the
// card on screen.
func (a *App) consentGate() chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.consenting == nil {
		a.consenting = make(chan struct{}, 1)
		a.consenting <- struct{}{}
	}
	return a.consenting
}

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
// allow once, allow for this chat, or deny. Everything shown comes from the server, so it is cleaned of terminal escapes first. Concurrent
// prompts wait their turn so a second prompt never dismisses the first, and dismissing or replacing the card answers deny right away.
func (a *App) Consent(ctx context.Context, ask harness.DeviceConsent) harness.DeviceDecision {
	gate := a.consentGate()
	select {
	case <-gate:
		defer func() { gate <- struct{}{} }()
	case <-ctx.Done():
		return harness.DeviceDeny
	}
	a.mu.Lock()
	kit := a.kit
	a.mu.Unlock()
	if kit == nil || kit.Env.Send == nil || kit.Env.Ctx != nil && kit.Env.Ctx.Err() != nil || ctx.Err() != nil {
		return harness.DeviceDeny
	}
	line := render.CleanLine
	detail := render.Clean(ask.Detail)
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
	answer := make(chan harness.DeviceDecision, 1)
	reply := func(decision harness.DeviceDecision) {
		select {
		case answer <- decision:
		default:
		}
	}
	var shown wm.Card
	var shownMu sync.Mutex
	go kit.Apply(func() tea.Cmd {
		if ctx.Err() != nil {
			reply(harness.DeviceDeny)
			return nil
		}
		cmd := kit.PickAsked(nil, tui.Ask{Closed: func() tea.Cmd {
			reply(harness.DeviceDeny)
			return nil
		}}, "Act on this computer?", intro, "answer", choices, "deny", func(choice tui.Choice) tea.Cmd {
			decision := harness.DeviceDeny
			switch choice.ID {
			case "once":
				decision = harness.DeviceAllowOnce
			case "session":
				decision = harness.DeviceAllowSession
			}
			reply(decision)
			return nil
		})
		shownMu.Lock()
		shown = kit.WM.Overlay()
		shownMu.Unlock()
		return cmd
	})
	var appDone <-chan struct{}
	if kit.Env.Ctx != nil {
		appDone = kit.Env.Ctx.Done()
	}
	select {
	case decision := <-answer:
		return decision
	case <-appDone:
		return harness.DeviceDeny
	case <-ctx.Done():
		// The server stopped waiting: the card goes away without an answer.
		go kit.Apply(func() tea.Cmd {
			shownMu.Lock()
			card := shown
			shownMu.Unlock()
			if card != nil && kit.WM.ShowsOverlay(card) {
				return kit.WM.DismissCard(card)
			}
			return nil
		})
		return harness.DeviceDeny
	}
}
