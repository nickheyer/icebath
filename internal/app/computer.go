package app

import (
	"context"
	"slices"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/harness"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// DeviceControl reads and changes whether this computer is offered to the agent of a server on another machine.
type DeviceControl interface {
	// DeviceMode returns off, ask or always.
	DeviceMode() string
	// SetDeviceMode switches the mode, keeps it on this computer and tells the server the window is connected to.
	SetDeviceMode(mode string) error
}

// Maximum detail length shown inline on the consent card in runes. Longer details are truncated with an option to view the full text.
const consentDetailMost = 4_000

// consentWhole is the choice ID that opens the full detail viewer for a truncated command.
const consentWhole = "all"

// consentText builds the consent card text. Because everything in ask comes from the server and model and
// allowing executes the exact payload sent, term.Reveal renders every control character, escape sequence, and
// invisible or directional character as a visible escape rather than letting the terminal interpret or hide it.
// intro holds the warning lines, summary, and origin above the choices. detail is the truncated inline text,
// and whole is the complete revealed text for the scrollable viewer.
func consentText(ask harness.DeviceConsent) (intro []string, detail, whole string) {
	revealed := false
	line := func(text string) string {
		shown := term.Reveal(text)
		revealed = revealed || shown != text
		return strs.Line(shown)
	}
	summary := line(ask.Summary)
	asked := "Asked for chat " + line(ask.Session) + " in profile " + line(ask.Profile) + " with the " + line(ask.Tool) + " tool."
	whole = term.Reveal(ask.Detail)
	revealed = revealed || whole != ask.Detail
	detail = whole
	if revealed {
		intro = append(intro, "This command contains hidden or control characters, shown here as escapes.")
	}
	if all := []rune(whole); len(all) > consentDetailMost {
		detail = string(all[:consentDetailMost]) + "\n[" + strs.Count(len(all)-consentDetailMost, "more character") + " not shown here]"
		intro = append(intro, "The command is longer than this card shows, and allowing it runs all of it. Choose \"Show the whole "+
			"command\" to read the rest before you answer.")
	}
	return append(intro, summary, asked), detail, whole
}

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

// Consent prompts the user to approve an action requested by a remote server's agent on this machine
// (allow once, allow for this chat, or deny). Payloads are never sanitized: consentText escapes all hidden
// and control characters visually, and long commands can be inspected in full before answering.
// Concurrent prompts queue via consentGate so a new prompt never overwrites an active one, and dismissing
// or replacing the card denies immediately.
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
	intro, detail, whole := consentText(ask)
	choices := []tui.Choice{
		{ID: "once", Title: "Allow once", Detail: detail},
		{ID: "session", Title: "Allow for this chat", Detail: detail},
		{ID: "deny", Title: "Deny", Detail: detail},
	}
	if detail != whole {
		choices = append(choices, tui.Choice{ID: consentWhole, Title: "Show the whole command", Detail: detail, Verb: "show"})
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
	showing := func(card wm.Card) {
		shownMu.Lock()
		shown = card
		shownMu.Unlock()
	}
	// present displays the prompt and re-runs after viewing the full command while holding consentGate
	// so no other prompt can interrupt before the user answers.
	var present func() tea.Cmd
	// read opens the full detail in a scrollable card. Closing it returns to the prompt without answering.
	read := func() tea.Cmd {
		lines := append(slices.Clone(intro), "")
		lines = append(lines, strings.Split(whole, "\n")...)
		page := cards.NewPage(kit.Env, cards.PageSpec{Title: "The whole command", Key: "computer.consent.whole",
			Lines: func(int) []string { return lines }})
		hub, cmd := kit.Show("computer.consent.whole", page)
		// Keep this card sticky so opening another overlay temporarily covers it rather than closing it.
		hub.Stick()
		hub.OnClose(func() tea.Cmd { return present() })
		showing(hub)
		return cmd
	}
	present = func() tea.Cmd {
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
			case consentWhole:
				return read()
			case "once":
				decision = harness.DeviceAllowOnce
			case "session":
				decision = harness.DeviceAllowSession
			}
			reply(decision)
			return nil
		})
		showing(kit.WM.Overlay())
		return cmd
	}
	go kit.Apply(present)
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
