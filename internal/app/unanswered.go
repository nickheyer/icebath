package app

import (
	"time"

	tea "charm.land/bubbletea/v2"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/pkg/calls"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// askAgainScreen identifies the screen action that retries timed-out server requests.
const askAgainScreen = "ask_again"

// RequestWait returns the configured server RPC timeout, or 0 for unlimited.
func (a *App) RequestWait() time.Duration {
	return a.config.GetDuration(appconfig.RequestWait)
}

// Unanswered prompts the user to retry a timed-out server RPC and waits up to calls.Offered for confirmation.
// Returns false immediately when the TUI is not running.
func (a *App) Unanswered(timed *calls.TimedOut) bool {
	a.mu.Lock()
	kit := a.kit
	a.mu.Unlock()
	if kit == nil || kit.Env.Send == nil {
		return false
	}
	answer := make(chan bool, 1)
	a.asking.Lock()
	a.asked = append(a.asked, answer)
	a.asking.Unlock()
	defer a.unask(answer)
	// timed.Said() warns if a mutating request may already have taken effect on the server.
	text := timed.Said()
	if key := kit.Env.Keys.Reach("open." + askAgainScreen); key != "" {
		text += " Press " + key + " to retry."
	}
	// Dispatch the toast from a separate goroutine so Send blocks only until the UI loop accepts it.
	go kit.Apply(func() tea.Cmd { return kit.WM.Toast(text, wm.Warn, calls.Offered) })
	timer := time.NewTimer(calls.Offered)
	defer timer.Stop()
	select {
	case again := <-answer:
		return again
	case <-timer.C:
	case <-kit.Env.Ctx.Done():
	}
	return false
}

// unask removes a timed-out call channel from the pending retry list.
func (a *App) unask(answer chan bool) {
	a.asking.Lock()
	defer a.asking.Unlock()
	for i, waiting := range a.asked {
		if waiting == answer {
			a.asked = append(a.asked[:i], a.asked[i+1:]...)
			return
		}
	}
}

// unanswered reports whether any timed-out RPC is awaiting retry confirmation.
func (a *App) unanswered() bool {
	a.asking.Lock()
	defer a.asking.Unlock()
	return len(a.asked) > 0
}

// askAgain confirms retries for all pending timed-out RPCs.
func (a *App) askAgain() {
	a.asking.Lock()
	defer a.asking.Unlock()
	for _, answer := range a.asked {
		select {
		case answer <- true:
		default:
		}
	}
	a.asked = nil
}

// againScreen returns the action screen bound to retry pending timed-out server requests.
func (a *App) againScreen() tui.Screen {
	return tui.Screen{ID: askAgainScreen, Title: "Ask again", Short: "Retry the timed-out server request",
		Actions: []keys.Action{keys.Leading("", "open."+askAgainScreen, "ask again", "Retry the timed-out server request", "W")},
		Ready:   func(*tui.Kit) bool { return a.unanswered() },
		Open: func(*tui.Kit, string) tea.Cmd {
			a.askAgain()
			return nil
		}}
}
